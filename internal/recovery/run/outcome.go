package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// ClassifyOutcome says how a deploy ended in the words of the outcome catalog: err is what Deploy returned (nil when it
// closed SUCCEEDED) and rep the Report built with it.
func ClassifyOutcome(err error, rep Report, service, stage string) (outcome.ID, outcome.Facts) {
	id, f := classifyOutcome(err, rep, service, stage)
	switch id {
	case outcome.Interrupted, outcome.Busy, outcome.BlockedOther:
		src := rep.Functions
		if len(src) == 0 {
			src = rep.Observed
		}
		for _, fn := range src {
			if fn.From == "" {
				continue // a function created by this deploy has no previous version to go back to
			}
			fn.Name = shortFunction(fn.Name, service, stage)
			f.State = append(f.State, fn)
		}
	}
	var also *AlsoFailedError
	if errors.As(err, &also) { // the functions that failed besides the one the outcome is about
		f.Reason = ShortReason(err)
		for _, a := range also.Also {
			f.Also = append(f.Also, outcome.FailedFunction{Function: shortFunction(a.Function, service, stage), Reason: a.Reason})
		}
	}
	return id, f
}

func classifyOutcome(err error, rep Report, service, stage string) (outcome.ID, outcome.Facts) {
	f := outcome.Facts{Service: service, Stage: stage, Operation: rep.OperationID}
	if err == nil {
		if rep.SupersededBy != "" {
			f.LiveSHA = rep.SupersededBy
			return outcome.Superseded, f
		}
		if rep.NoChange {
			return outcome.NoOp, f
		}
		if rep.Result == string(model.OpSucceeded) {
			return outcome.Succeeded, f
		}
	}
	var (
		rolled  *RolledBackError
		blocked *BlockedError
		busy    *BusyError
		stale   *planner.StalePackageError
		failed  *OperationFailedError
		pkg     *PackageError
		val     *alias.ValidationError
		hc      *alias.HealthcheckError
		sb      *ServiceBlockedError
		drift   *planner.DriftError
		nd      *NotDeployedError
		split   deployer.RoleCompatibilityError
	)
	switch {
	case errors.As(err, &rolled):
		f.Operation = rolled.OpID
		switch {
		case errors.As(err, &val):
			f.Function, f.Version = shortFunction(val.Function, service, stage), val.Version
			f.LiveVersion, f.Percent, f.ErrorRate, f.Threshold = val.LiveVersion, val.Percent, val.ErrorRate, val.Threshold
			f.Hold, f.HoldKind = val.Waited, val.WaitKind
			switch val.Kind {
			case alias.ValidationNoData, alias.ValidationCloudWatch:
				f.Detail = noDataDetail(val, f.Function)
				return outcome.RolledBackNoData, f
			default:
				f.Detail = val.Reason
				return outcome.RolledBackErrors, f
			}
		case errors.As(err, &hc):
			f.Function, f.Version = shortFunction(hc.Function, service, stage), hc.Qualifier
			f.LiveVersion, f.Percent, f.Reason = hc.LiveVersion, hc.Percent, ShortReason(hc)
			f.Detail = fmt.Sprintf("the healthcheck of %s failed: %s", f.Function, hc.Reason)
			return outcome.RolledBackHealthcheck, f
		}
		f.Detail = firstLine(rolled.Cause)
		return outcome.RolledBackOther, f
	case errors.As(err, &blocked):
		f.Operation = blocked.OpID
		if errors.As(err, &drift) {
			f.Detail = drift.Summary()
			return outcome.BlockedDrift, f
		}
		f.Detail = fmt.Sprintf("block reason %s", blocked.Reason)
		switch blocked.Reason {
		case model.BlockDrift:
			return outcome.BlockedDrift, f
		case model.BlockAWSError, model.BlockAWSResultUnknown, model.BlockCheckFailed:
			return outcome.BlockedRollbackFailed, f
		}
		return outcome.BlockedOther, f
	case errors.As(err, &sb):
		f.Operation = sb.OpID
		if sb.Reason == model.BlockDrift {
			// The operation that blocked the service was a drift: say so, with what changed, and not "resume or roll back".
			f.Detail = sb.Detail
			return outcome.BlockedDrift, f
		}
		f.Detail = fmt.Sprintf("operation %s left the service blocked", sb.OpID)
		return outcome.BlockedOther, f
	case errors.As(err, &busy):
		f.HolderOp, f.HolderRun = busy.OpID, busy.RunID
		if busy.LeaseExpiresAt > 0 {
			f.LeaseExpiresAt = time.UnixMilli(busy.LeaseExpiresAt)
		}
		f.Waited, f.LeaseExpired = busy.Waited, busy.LeaseExpired
		f.Interrupted, f.HolderCommit = busy.Interrupted, busy.Commit
		return outcome.Busy, f
	case errors.Is(err, ErrOnboardBusy):
		return outcome.Busy, f
	case errors.As(err, &stale):
		f.Base, f.Current = stale.Base, stale.Current
		return outcome.StalePackage, f
	case errors.As(err, &hc):
		// The healthcheck of the new version failed before it got traffic (PREFLIGHT): nothing changed, the deploy ends FAILED.
		f.Function, f.Version, f.LiveVersion = shortFunction(hc.Function, service, stage), hc.Qualifier, hc.LiveVersion
		f.Detail = hc.Reason
		if hc.StatusRule && hc.Status > 0 {
			f.Detail = fmt.Sprintf("HTTP %d", hc.Status)
		}
		return outcome.PreflightFailed, f
	case errors.As(err, &failed):
		f.Operation = failed.OpID
		f.Detail = firstLine(failed.Cause)
		if failed.Reason == model.FailPreflightRefused {
			return outcome.PreflightFailed, f
		}
		return outcome.Failed, f
	case errors.As(err, &nd):
		f.Operation = nd.OpID
		f.Detail = fmt.Sprintf("this request already ended %s", nd.Status)
		if nd.Status == model.OpRolledBack {
			return outcome.RolledBackOther, f
		}
		return outcome.Failed, f
	case errors.Is(err, ErrResumeRequired), errors.Is(err, ErrRenewalFailed), errors.Is(err, context.Canceled):
		f.Detail = firstLine(err)
		return outcome.Interrupted, f
	case errors.Is(err, strategy.ErrInvalid):
		// Every problem of the rollout configuration, one per line: the developer fixes them all in one push.
		f.Detail = err.Error()
		return outcome.ConfigError, f
	case errors.Is(err, ErrInvalidInput):
		f.Detail = firstLine(err)
		return outcome.ConfigError, f
	case errors.As(err, &pkg):
		f.Detail = firstLine(pkg.Cause)
		return outcome.AWSError, f
	case errors.As(err, &split) && split.SplitAlias:
		// An earlier deploy stopped midway and left the alias at a rollout stage; the preflight refuses before any reservation.
		// It is the interrupted outcome: the earlier deploy was left half way and the way out is resume or rollback.
		f.Function = shortFunction(split.FunctionName, service, stage)
		f.Detail = fmt.Sprintf("alias %s of %s already splits traffic: an earlier deploy stopped midway and left a rollout stage in place", split.Alias, f.Function)
		return outcome.Interrupted, f
	}
	f.Detail = firstLine(err)
	switch telemetry.ClassifyError(err) {
	case telemetry.ClassThrottle:
		return outcome.AWSThrottled, f
	case telemetry.ClassTimeout, telemetry.ClassServer5xx, telemetry.ClassPermission, telemetry.ClassNotFound, telemetry.ClassLostResponse, telemetry.ClassCapacity:
		return outcome.AWSError, f
	}
	if err == nil {
		f.Detail = ""
	}
	return outcome.Failed, f
}

// BuildOutcome is the outcome.json of a deploy.
func BuildOutcome(err error, rep Report, service, stage string, env outcome.Env) outcome.Outcome {
	id, f := ClassifyOutcome(err, rep, service, stage)
	fns := append([]outcome.Function(nil), rep.Functions...)
	stopped := id == outcome.Interrupted || id == outcome.Busy || id == outcome.BlockedOther
	for i := range fns {
		if !stopped {
			fns[i].Percent = 0 // the share of traffic is only told while the deploy is stopped midway
		}
		switch {
		case id == outcome.Succeeded:
			fns[i].Result = "SUCCEEDED"
		case strings.HasPrefix(string(id), "rolled_back"):
			fns[i].Result = "ROLLED_BACK"
		case stopped && fns[i].Percent > 0 && fns[i].Percent < 100:
			fns[i].Result = outcome.ResultSplit // live traffic is split between the previous and the new version right now
		case stopped && fns[i].Percent >= 100:
			fns[i].Result = outcome.ResultMoved // the alias is whole on the new version but the deploy did not finish
		case strings.HasPrefix(string(id), "blocked"):
			fns[i].Result = "BLOCKED"
		default:
			fns[i].Result = "NOT_DEPLOYED"
		}
	}
	env.TraceID = rep.TraceID
	o := outcome.Build(id, f, rep.ExitCode, rep.Warnings, fns, env)
	if strings.HasPrefix(string(id), "rolled_back") && rep.Result == string(model.OpRolledBack) {
		// Only a deploy that rolled itself back knows these (the rollback and revert commands build their own outcome).
		o.PreviousCommit, o.PreviousVersion, o.RollbackStartedAt, o.RollbackFinishedAt = rep.PreviousCommit, rep.PreviousVersion, rep.RollbackStartedAt, rep.RollbackFinishedAt
	}
	return o
}

// annotateOutcome puts the catalog title and action of a deploy that did not succeed on the run span.
func annotateOutcome(ctx context.Context, err error, rep Report, in Input) {
	if err == nil && rep.ExitCode == ExitOK {
		return
	}
	id, f := ClassifyOutcome(err, rep, in.Service, in.Stage)
	title, _, action := outcome.Of(id, f)
	telemetry.SetRunError(ctx, telemetry.ErrorInfo{ID: string(id), Title: title, Action: action})
}

func noDataDetail(v *alias.ValidationError, fn string) string {
	if v.Kind == alias.ValidationCloudWatch {
		return "CloudWatch could not be read, so the traffic of " + fn + " is not approved blind"
	}
	// The reason of the validation already says what blue did before the deploy and what was waited for.
	if tail, ok := strings.CutPrefix(v.Reason, "no invocation datapoints for green over the rollout: "); ok {
		return tail
	}
	return fmt.Sprintf("no invocation datapoints for version %s of %s", v.Version, fn)
}

// shortFunction drops the "<service>-<stage>-" prefix of an AWS function name.
func shortFunction(name, service, stage string) string {
	return strings.TrimPrefix(name, service+"-"+stage+"-")
}

// firstLine is the first line of an error, bounded.
func firstLine(err error) string {
	if err == nil {
		return ""
	}
	s, _, _ := strings.Cut(err.Error(), "\n")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// AlsoFailed is a function that failed in the same run as the cause of the operation, with a short reason.
type AlsoFailed struct{ Function, Reason string }

// AlsoFailedError carries the other functions that failed in a run. It is the error of the operation (Err) with them attached for
// the outcome: errors.As finds the typed cause through it exactly as without it, so nothing about the rollback or the exit code changes.
type AlsoFailedError struct {
	Err  error
	Also []AlsoFailed
}

func (e *AlsoFailedError) Error() string { return e.Err.Error() }

// Unwrap exposes the error of the operation.
func (e *AlsoFailedError) Unwrap() error { return e.Err }

// ShortReason is why a function failed in a few words, for the list of a failure of several.
func ShortReason(err error) string {
	var hc *alias.HealthcheckError
	var val *alias.ValidationError
	switch {
	case errors.As(err, &hc):
		if hc.StatusRule && hc.Status > 0 {
			return fmt.Sprintf("HTTP %d", hc.Status)
		}
		return hc.Reason
	case errors.As(err, &val):
		switch val.Kind {
		case alias.ValidationNoData, alias.ValidationCloudWatch:
			return "no invocation data"
		case alias.ValidationErrors:
			return "too many errors"
		}
		return "not validated"
	}
	s := firstLine(err)
	if len(s) > 80 {
		s = s[:80] + "…"
	}
	return s
}
