package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/prune"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// finish is the end of a plan that ran to the last step: X9, then the close.
func (x *executor) finish() (*Result, error) {
	if err := x.ctx.Err(); err != nil {
		return x.fail(err)
	}
	x.applyLogRetention()
	x.prune()
	x.pruneSecrets()
	return x.closeWith(model.DirectionForward, nil)
}

// closeWith is the end of an operation: a NEW observation of AWS (checked), the
// baseline of the new generation written from it, and the close (S5), which releases
// the lease in the same transaction. A FORWARD close ends SUCCEEDED; a ROLLBACK close
// (the operation was moved to ROLLING_BACK first) ends ROLLED_BACK with cause.
func (x *executor) closeWith(dir model.Direction, cause error) (*Result, error) {
	final, err := x.observeFinal(dir == model.DirectionForward)
	if err != nil {
		return x.fail(fmt.Errorf("observing AWS after the steps: %w", err))
	}
	if err := x.checkFinal(final, dir == model.DirectionForward); err != nil {
		return x.fail(err)
	}
	for _, f := range x.plan.Functions { // deleted: gone from AWS, so gone from the baseline
		if fs := final.Functions[f.Key]; f.Class == model.ClassDelete && !fs.Exists {
			delete(final.Functions, f.Key)
		}
	}
	final, err = x.carryRest(final)
	if err != nil {
		return x.fail(err)
	}
	op, err := x.r.d.Store.GetOp(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return x.fail(fmt.Errorf("run: read OP before closing: %w", err))
	}
	next := op.BaseGeneration + 1
	ref, err := x.r.d.Baseline.Put(x.ctx, x.r.in.Service, x.r.in.Stage, next, final)
	if err != nil {
		return x.fail(fmt.Errorf("run: write the baseline of generation %d: %w", next, err))
	}
	// The renewal ends before the close: the close releases the lease, and a renewal
	// that lands after it would be refused by the fence and report a lost lease.
	if x.s.renewer != nil {
		x.s.renewer.Stop()
	}
	cin := store.CloseInput{
		PK: x.s.PK, OpID: x.opID, OpRevision: op.Revision, Fence: x.s.Lease.Fence(), BaseGeneration: op.BaseGeneration,
		Baseline: ref, Direction: dir, ClosedAt: x.r.clk.Now(),
	}
	_, err = retryWrite(x.ctx, x.r.clk, func() (store.WriteInfo, error) { return store.WriteInfo{}, x.r.d.Store.Close(x.ctx, cin) })
	if err != nil {
		return x.fail(fmt.Errorf("run: close the operation: %w", err))
	}
	telemetry.UpdateRun(x.s.Ctx, telemetry.RunInfo{ClosedGeneration: next})
	res := x.result()
	res.ClosedGeneration = next
	if dir == model.DirectionRollback {
		telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeRolledBack})
		res.Status = model.OpRolledBack
		x.mu.Lock()
		moved, start, end := slices.Clone(x.moveOrder), x.rbStart, x.rbEnd
		x.mu.Unlock()
		if !start.IsZero() {
			res.RollbackStartedAt, res.RollbackFinishedAt = start.Unix(), end.Unix()
		}
		res.PreviousCommit, res.PreviousVersion = previousCommitOf(x.ctx, x.r.d.Store, x.s.PK, op.BaseGeneration, moved)
		return res, &RolledBackError{OpID: x.opID, Cause: cause}
	}
	telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeSucceeded})
	res.Status = model.OpSucceeded
	return res, nil
}

// RolledBackError: a step failed after the alias of a function moved, the previous
// version was restored and the operation closed ROLLED_BACK. This package is not what
// AWS runs: the exit code is not 0. Cause is the failure.
type RolledBackError struct {
	OpID  string
	Cause error
}

func (e *RolledBackError) Error() string {
	return fmt.Sprintf("run: operation %q rolled back: %v", e.OpID, e.Cause)
}

// Unwrap exposes the failure.
func (e *RolledBackError) Unwrap() error { return e.Cause }

// FinalStateError: the observation after the steps is not a state that can become
// the last good one.
type FinalStateError struct{ Reason string }

func (e *FinalStateError) Error() string {
	return "run: the state after the steps is not closable: " + e.Reason
}

// Is makes errors.Is(err, ErrAliasMismatch) true: it is the same family of refusal.
func (e *FinalStateError) Is(t error) bool { return t == ErrAliasMismatch }

// Bound of the wait for provisioned concurrency that is still IN_PROGRESS when the steps
// are done: moving an alias that has it re-provisions it for the new version (about 3
// minutes on AWS, T0 run 272be83e) and only then do the RevisionIds of the alias and
// of both versions settle. 90 reads 10 s apart is the 15 minutes of the runtime
// step's own wait (runtime.DefaultPollTimeout).
const provisionedFinalTries = 90

// provisionedSettling: a function of the observation has provisioned concurrency that
// has not reached READY (or FAILED) yet.
func provisionedSettling(snap model.Snapshot) bool {
	for _, fs := range snap.Functions {
		if fs.Exists && fs.ProvisionedConcurrency != nil && fs.ProvisionedStatus == "IN_PROGRESS" {
			return true
		}
	}
	return false
}

// observeFinal reads AWS after the steps: the functions of the package and the ones
// the plan deleted. A function that is still Pending or updating is waited for (the
// same bounded wait as the plan, and the same stability check, planner.Classify); a
// Failed one refuses. Provisioned concurrency that is still IN_PROGRESS (an alias move
// re-provisions it) is waited for too and the observation is repeated once it is READY,
// so that the baseline carries the RevisionIds of after it: it is not a failed deploy.
// If it never gets there a forward close refuses (FinalStateError, BLOCKED CHECK_FAILED), the
// package asking for provisioned concurrency or not; a rollback close does not (it writes what
// AWS has).
func (x *executor) observeFinal(forward bool) (model.Snapshot, error) {
	targets := targetsFor(x.s.Manifest, nil)
	for _, f := range x.plan.Functions {
		if f.Class == model.ClassDelete {
			targets = append(targets, observe.Target{Key: f.Key, Name: f.Name})
		}
	}
	pending, settled := 0, 0
	reobserve := false // the observation that first saw READY read the versions before it: read again
	fullRead := false  // the pass after that re-read: READY moves the RevisionIds of the whole alias
	var prev *model.Snapshot
	for {
		// The first pass reads every function. A later pass reads only the functions that were
		// still unsettled in the previous one; the others keep their first reading (a function
		// that was Active and settled is not read again: a change made by someone else to it
		// during the wait is not seen by this close).
		want := targets
		if prev != nil && !reobserve && !fullRead {
			want = unsettledTargets(*prev, targets)
		}
		fullRead = false
		fresh, err := x.r.observe(want)
		if err != nil {
			return fresh, err
		}
		snap := fresh
		if prev != nil {
			snap = mergeReadings(*prev, fresh, want)
		}
		prev = &snap
		_, cerr := planner.Classify(planner.ClassifyInput{Manifest: x.s.Manifest, Snapshot: snap})
		switch {
		case errors.Is(cerr, planner.ErrClassifyPending) && pending+1 < stableTries:
			pending++
			if err := x.r.clk.Sleep(x.ctx, stableWait); err != nil {
				return snap, err
			}
			telemetry.ObserveRetry(x.ctx, stableWait)
		case provisionedSettling(snap) && settled < provisionedFinalTries:
			// Not a failure and not the baseline yet: the RevisionIds change when it is READY.
			settled++
			reobserve = true
			if err := x.r.clk.Sleep(x.ctx, stableWait); err != nil {
				return snap, err
			}
			telemetry.ObserveRetry(x.ctx, stableWait)
		case errors.Is(cerr, planner.ErrClassifyUnstable):
			return snap, &FinalStateError{Reason: "a function is not Active with a successful last update"}
		case reobserve:
			reobserve = false
			fullRead = true
		case forward && provisionedSettling(snap):
			// The wait is exhausted: whether or not the package asks for provisioned concurrency
			// (checkFinal only compares what it asks), the baseline would carry IN_PROGRESS and the
			// RevisionIds from before it settles, which the next deploy would read as drift.
			return snap, &FinalStateError{Reason: "provisioned concurrency is still IN_PROGRESS after the bounded wait: the baseline would carry RevisionIds that are about to change"}
		default:
			return snap, nil
		}
	}
}

// unsettledTargets is the subset of targets that the previous reading left unsettled: a
// function still Pending or with an update in progress, or whose provisioned concurrency is
// IN_PROGRESS, and any target it did not read.
func unsettledTargets(prev model.Snapshot, targets []observe.Target) []observe.Target {
	var out []observe.Target
	for _, t := range targets {
		fs, ok := prev.Functions[t.Key]
		if !ok || (fs.Exists && (fs.State == "Pending" || fs.LastUpdateStatus == "InProgress" ||
			(fs.ProvisionedConcurrency != nil && fs.ProvisionedStatus == "IN_PROGRESS"))) {
			out = append(out, t)
		}
	}
	return out
}

// mergeReadings is the previous reading with the functions of reread replaced by the fresh ones.
func mergeReadings(prev, fresh model.Snapshot, reread []observe.Target) model.Snapshot {
	out := model.Snapshot{Functions: make(map[string]model.FunctionSnapshot, len(prev.Functions))}
	for k, fs := range prev.Functions {
		out.Functions[k] = fs
	}
	for _, t := range reread {
		if fs, ok := fresh.Functions[t.Key]; ok {
			out.Functions[t.Key] = fs
		}
	}
	return out
}

// IncompleteBaselineError says which function the final observation cannot turn
// into a baseline that the next deploy can compare against. A baseline without
// the RevisionId of the published configuration would read as "no drift" later
// (L3 treats a missing side as not comparable), so closing refuses instead.
type IncompleteBaselineError struct {
	Function string
	Missing  string
}

func (e *IncompleteBaselineError) Error() string {
	return fmt.Sprintf("%v: function %q: %s (the baseline would not be comparable)", ErrIncompleteSnapshot, e.Function, e.Missing)
}

// Is makes errors.Is(err, ErrIncompleteSnapshot) true.
func (e *IncompleteBaselineError) Is(t error) bool { return t == ErrIncompleteSnapshot }

// checkFinal compares the new observation with what this run did, before it
// becomes the baseline: every function of the package exists, its alias serves
// only the version this run published (forward, when it published one), the
// observation carries what a later comparison needs, the deleted functions are
// gone, and the fields the package asks for are what AWS reports: provisioned
// concurrency READY and equal, reserved concurrency equal, tags present.
// Asynchronous invoke is NOT compared (its observed shape is not the package's):
// a documented limit of the final check.
func (x *executor) checkFinal(final model.Snapshot, forward bool) error {
	for _, f := range x.plan.Functions {
		if f.Class == model.ClassDelete && forward {
			if fs, ok := final.Functions[f.Key]; ok && fs.Exists {
				return &FinalStateError{Reason: "a function the plan deleted still exists"}
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(x.s.Manifest.Functions)) {
		fs, ok := final.Functions[key]
		if !ok || !fs.Exists {
			return fmt.Errorf("%w: function %q does not exist after the steps", ErrIncompleteSnapshot, key)
		}
		if fs.Published.RevisionID == "" {
			return &IncompleteBaselineError{Function: key, Missing: "no RevisionId of the published configuration"}
		}
		if fs.AliasName == "" {
			return &IncompleteBaselineError{Function: key, Missing: "no alias"}
		}
		if !forward {
			continue
		}
		if v := x.versions[key]; v != "" && !x.restored[key] {
			if w, only := fs.AliasRouting[v]; len(fs.AliasRouting) != 1 || !only || w != 1 {
				return fmt.Errorf("%w: the alias of %q does not serve only the version this run published", ErrAliasMismatch, key)
			}
		}
		m := x.s.Manifest.Functions[key]
		if want, ok := cfgInt32Ptr(m, planner.ClassifyKeyProvisioned); ok && want != nil {
			if fs.ProvisionedConcurrency == nil || *fs.ProvisionedConcurrency != *want || fs.ProvisionedStatus != "READY" {
				return &FinalStateError{Reason: fmt.Sprintf("function %q: provisioned concurrency is not the requested one and READY", key)}
			}
		}
		if want, ok := cfgInt32Ptr(m, planner.ClassifyKeyReservedConcurrency); ok && want != nil {
			if fs.ReservedConcurrency == nil || *fs.ReservedConcurrency != *want {
				return &FinalStateError{Reason: fmt.Sprintf("function %q: reserved concurrency is not the requested one", key)}
			}
		}
		for k, v := range cfgMap(m, planner.ClassifyKeyTags) {
			if got, has := fs.Tags[k]; !has || got != v {
				return &FinalStateError{Reason: fmt.Sprintf("function %q: tag %q is not as requested", key, k)}
			}
		}
	}
	return nil
}

// ErrAliasMismatch: the alias is not where this run left it.
var ErrAliasMismatch = errors.New("run: the alias is not where the deploy left it")

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrAliasMismatch) || errors.Is(err, ErrUnsupportedPlan) {
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}

// applyLogRetention sets the retention of each function's log group, as the
// non-recoverable deploy does (deployer.applyLogRetention): after the deploy
// succeeded, one PutRetentionPolicy per function with logRetentionDays > 0 (the
// call is idempotent, so there is no read first), a missing log group skipped, and
// a failure only a warning. It is not a step: it has no ledger row, no INTENT and
// nothing to verify or retry, so it cannot leave the operation in an ambiguous
// state. It runs after the last step (the traffic is already where it is going to
// stay) and before the final checks of the close, with the lease held, so a deploy that starts right
// after the release cannot interleave with it; every call goes through the lease
// Guard. A rolled-back or failed operation never reaches it, as in the
// non-recoverable deploy.
func (x *executor) applyLogRetention() {
	logs := x.r.d.Clients.Logs
	if logs == nil {
		return
	}
	for _, key := range slices.Sorted(maps.Keys(x.s.Manifest.Functions)) {
		fn := x.s.Manifest.Functions[key]
		days := manifestInt(fn.Config["logRetentionDays"])
		if days <= 0 {
			continue
		}
		if err := x.s.Lease.Guard(); err != nil {
			x.warn(fmt.Sprintf("%s: setting log retention skipped: %v", fn.Name, err))
			return
		}
		if _, err := deployer.SetLogRetention(x.ctx, logs, deployer.LogGroupName(fn.Name), days); err != nil {
			x.warn(fmt.Sprintf("%s: setting log retention failed: %v", fn.Name, err))
		}
	}
}

// manifestInt is the integer of a SET manifest field (0 when it is absent, not
// SET or not a number). The value is an int in memory and a float64 after the
// JSON round trip of the package.
func manifestInt(f model.ManifestField) int {
	if f.Action != model.FieldSet {
		return 0
	}
	switch v := f.Value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}

// prune is X9. It never fails the deploy: a prune error is information. It runs
// BEFORE the close, while the lease is held, so a deploy that starts right after
// the release cannot interleave with it, and it protects the version of the last
// good baseline (still the rollback target until the close) and every version an
// alias serves. Every delete goes through the lease Guard.
func (x *executor) prune() {
	keep := x.r.in.KeepVersions
	if keep <= 0 {
		return
	}
	var fns []prune.Function
	for _, key := range slices.Sorted(maps.Keys(x.s.Manifest.Functions)) {
		name := x.s.Manifest.Functions[key].Name
		fn := prune.Function{Name: name, Keep: keep, BaselineObserved: true, OpenVersionsObserved: true}
		fn.Baseline = servedVersion(x.s.Baseline.Functions[key])
		// No other operation is open: this run holds the service (the lease), so the
		// only open versions are its own, and those are the alias target or newer.
		// The aliases are listed only if the version list leaves something to delete (prune.Function.LoadAliases).
		fn.LoadAliases = func() ([]prune.Alias, error) { return x.listAliases(name) }
		fns = append(fns, fn)
	}
	// The pass runs in the pool of the run (Input.Concurrency; 1 is the serial pass of before): the version lists, the
	// alias lists and the deletes go through the limiter clients, so the pool never goes faster than the quota allows.
	// X9 writes no ledger step (it is not a lane): there is no order between its deletes to keep.
	results := prune.PruneN(x.ctx, x.r.d.Clients.reader(), guardedDeleter{del: x.r.d.Clients.Lambda, guard: func() error { return x.s.Lease.GuardStrong(x.ctx) }}, fns, x.r.in.concurrency())
	for _, r := range results {
		if r.HasFailures() {
			x.warn("prune: " + r.Summary())
		}
	}
}

// servedVersion is the version the alias of a snapshot serves ("" when none).
func servedVersion(fs model.FunctionSnapshot) string {
	for _, v := range slices.Sorted(maps.Keys(fs.AliasRouting)) {
		if _, err := strconv.Atoi(v); err == nil && fs.AliasRouting[v] >= 1 {
			return v
		}
	}
	return ""
}

// listAliases lists every alias of a function (all pages).
func (x *executor) listAliases(name string) ([]prune.Alias, error) {
	if x.r.d.Clients.Aliases == nil {
		return nil, errors.New("no alias lister")
	}
	var out []prune.Alias
	var marker *string
	for {
		page, err := x.r.d.Clients.Aliases.ListAliases(x.ctx, &lambda.ListAliasesInput{FunctionName: aws.String(name), Marker: marker})
		if err != nil {
			return nil, err
		}
		for _, a := range page.Aliases {
			al := prune.Alias{Name: aws.ToString(a.Name), Version: aws.ToString(a.FunctionVersion)}
			if a.RoutingConfig != nil {
				al.AdditionalVersions = slices.Sorted(maps.Keys(a.RoutingConfig.AdditionalVersionWeights))
			}
			out = append(out, al)
		}
		if marker = page.NextMarker; marker == nil || *marker == "" {
			return out, nil
		}
	}
}

// guardedDeleter puts the lease Guard (rule 5) in front of every DeleteFunction of
// X9: Prune calls AWS directly, outside the step engine.
type guardedDeleter struct {
	del   prune.Deleter
	guard func() error
}

func (g guardedDeleter) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	if err := g.guard(); err != nil {
		return nil, err
	}
	return g.del.DeleteFunction(ctx, in, opts...)
}

// iamActor is who signs an IAM removal in the OP: the hash or role the caller passed, "operator" when it passed none.
func iamActor(a telemetry.Actor) string {
	if a.String() == "" {
		return telemetry.ActorRole(telemetry.RoleOperator).String()
	}
	return a.String()
}
