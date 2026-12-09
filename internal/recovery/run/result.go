package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// EnvResultFile is the environment variable that names the result file (CI sets
// it: backend-ci C1 exports it, C3 reads it).
const EnvResultFile = "DRAFT_DEPLOY_RESULT_FILE"

// Exit codes of a recoverable deploy. 0 is the only success: every other code
// means "this package is not what AWS runs now", and CI must not go on.
const (
	// ExitOK: the operation closed SUCCEEDED (or an earlier run of this very
	// request had).
	ExitOK = 0
	// ExitFailed: the deploy stopped before it changed anything, or failed in a
	// way that left no record (bad input, an unusable package, a stale package).
	ExitFailed = 1
	// ExitBlocked: the service is BLOCKED (this run blocked it, or an earlier one
	// had). `status` says why and which command to run.
	ExitBlocked = 2
	// ExitNotDeployed: the request ended closed but this package is not live:
	// ROLLED_BACK, ADOPTED or CANCELLED.
	ExitNotDeployed = 3
	// ExitInProgress: an operation is still open (this run lost its lease before it
	// could record why, or the request belongs to an operation nobody is running).
	// takeover or resume decides.
	ExitInProgress = 4
	// ExitBusy: another run holds the service.
	ExitBusy = 5
	// ExitRollbackUnhealthy is RESERVED for `rollback`: the rollback closed
	// ROLLED_BACK (every alias back on its previous version) but a restored
	// function failed its informative healthcheck. No deploy or resume path returns
	// it and ExitCodeOf never maps a status to it; cmd/commands/rollback defines the
	// same constant and TestExitCodesMatchRun pins the parity.
	ExitRollbackUnhealthy = 6
)

// ExitCodeOf is the exit code for the status an operation ended with.
func ExitCodeOf(status model.OpStatus) int {
	switch status {
	case model.OpSucceeded, model.OpNoop:
		return ExitOK
	case model.OpBlocked:
		return ExitBlocked
	case model.OpRolledBack, model.OpAdopted, model.OpCancelled:
		return ExitNotDeployed
	case model.OpFailed:
		return ExitFailed
	}
	return ExitInProgress
}

// Report is the result file (schemaVersion 1) that backend-ci C3 reads to tell
// Slack how the deploy ended, written even when the exit code is not 0. It has
// no environment value, no secret and no free text of AWS.
type Report struct {
	SchemaVersion int `json:"schemaVersion"`
	// Result is SUCCEEDED, BLOCKED, ROLLED_BACK, ADOPTED, CANCELLED, IN_PROGRESS,
	// BUSY or FAILED.
	Result string `json:"result"`
	// NoChange is true when the package was already live and the deploy had nothing to do
	// (the operation is NOOP): Result is SUCCEEDED and no generation was closed.
	NoChange bool `json:"noChange,omitempty"`
	// Reason is the block reason code (model.BlockReason) when there is one.
	Reason string `json:"reason,omitempty"`
	// FailReason and FailedStep describe an operation that ended FAILED (no traffic
	// change): model.FailReason and the ledger step to blame.
	FailReason  string `json:"failReason,omitempty"`
	FailedStep  int64  `json:"failedStep,omitempty"`
	OperationID string `json:"operationId,omitempty"`
	// TraceID opens the operation in Datadog; empty when tracing is off.
	TraceID          string   `json:"traceId,omitempty"`
	ClosedGeneration int64    `json:"closedGeneration,omitempty"`
	Warnings         []string `json:"warnings,omitempty"`
	// SkippedFunctions are the functions the service config disables for the stage: not
	// built, published or wired, and left as they are in AWS.
	SkippedFunctions []string `json:"skippedFunctions,omitempty"`
	// FromGeneration, ToGeneration and RevertedFunctions are written by `revert` only (additive, omitempty; schemaVersion
	// stays 1): the generation the service was at before the revert, the generation whose versions the aliases went back
	// to, and the functions put on them (moved by this run or already there).
	FromGeneration    int64    `json:"fromGeneration,omitempty"`
	ToGeneration      int64    `json:"toGeneration,omitempty"`
	RevertedFunctions []string `json:"revertedFunctions,omitempty"`
	// Measurements are the stage-metrics lines (CloudWatch ingestion latency study), see Result.Measurements.
	Measurements []string `json:"measurements,omitempty"`
	// SupersededBy is the commit that is live when this deploy did nothing because it is the same commit or an older one
	// (Result SUCCEEDED, NoChange true, exit 0): see Supersede. Additive, omitempty.
	SupersededBy string `json:"supersededBy,omitempty"`
	// Functions are the functions that rolled out, for outcome.json. Not part of the result file.
	Functions []outcome.Function `json:"-"`
	// Observed is where the preflight found each function (From: live version; To and Percent when an alias splits traffic): the state
	// that interrupted, busy and blocked.other tell when the run itself moved nothing. Not part of the result file.
	Observed []outcome.Function `json:"-"`
	// PreviousCommit, RollbackStartedAt and RollbackFinishedAt are the rollback facts of Result, for outcome.json. Not part of the file.
	PreviousCommit, PreviousVersion       string `json:"-"`
	RollbackStartedAt, RollbackFinishedAt int64  `json:"-"`
	// ExitCode is what the process should exit with. Not part of the file.
	ExitCode int `json:"-"`
}

// WriteResultFile writes the report to path atomically (a temporary file in the
// same directory, then rename) with mode 0600. An empty path writes nothing.
func WriteResultFile(path string, r Report) error {
	if path == "" {
		return nil
	}
	r.SchemaVersion = 1
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".deploy-result-*")
	if err != nil {
		return fmt.Errorf("result file: %w", err)
	}
	name := tmp.Name()
	if _, err = tmp.Write(append(b, '\n')); err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if err == nil {
		err = os.Chmod(name, 0o600)
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("result file: %w", err)
	}
	return nil
}

// ErrResumeRequired: the request belongs to an open operation that nobody runs.
var ErrResumeRequired = errors.New("run: the request belongs to an open operation; use `status`, then takeover or resume")

// NotDeployedError: the request had already ended without making this package
// live (Status says how: ROLLED_BACK, ADOPTED or CANCELLED).
type NotDeployedError struct {
	OpID   string
	Status model.OpStatus
}

func (e *NotDeployedError) Error() string {
	return fmt.Sprintf("run: operation %q ended %s: this package was not deployed (it is not the one in AWS); use a NEW --request-id to try again", e.OpID, e.Status)
}

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		var nd *NotDeployedError
		if errors.Is(err, ErrResumeRequired) || errors.As(err, &nd) {
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}

// OperationFailedError: the operation ended FAILED: a forward deploy that changed no
// traffic. The service was released (AVAILABLE, same generation, no baseline written).
// Cause, when there is one, is why the deploy stopped.
type OperationFailedError struct {
	OpID   string
	Reason model.FailReason
	Step   int64
	Cause  error
}

func (e *OperationFailedError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("run: operation %q FAILED (%s, step %d): %v", e.OpID, e.Reason, e.Step, e.Cause)
	}
	return fmt.Sprintf("run: operation %q ended FAILED (%s, step %d): no traffic changed; use a new request id to try again", e.OpID, e.Reason, e.Step)
}

// Unwrap exposes why the deploy stopped.
func (e *OperationFailedError) Unwrap() error { return e.Cause }

// Deploy is the whole recoverable deploy: Run (reserve, observe, plan), Execute
// (steps, validation, prune, close, release) and Finish, in that order, for every
// disposition: a session that is Done or Resume also ends its deploy span.
// The Report is always filled (write it with WriteResultFile, exit with
// Report.ExitCode); the error is nil only for a SUCCEEDED operation.
func Deploy(ctx context.Context, d Deps, in Input) (rep Report, err error) {
	traceID := telemetry.TraceID(ctx)
	s, err := Run(ctx, d, in)
	if err != nil {
		return reportOfError(err, nil, traceID), err
	}
	defer func() {
		annotateOutcome(s.Ctx, err, rep, in)
		s.Finish(err)
	}()
	if id := telemetry.TraceID(s.Ctx); id != "" {
		traceID = id
	}
	switch s.Disposition {
	case DispositionDone:
		rep = reportOfStatus(s.Op.Status, s.Op.BlockReason, s.Op.SK, traceID)
		if s.Op.Status != model.OpSucceeded && s.Op.Status != model.OpNoop {
			err = &NotDeployedError{OpID: opIDOf(s.Op.SK), Status: s.Op.Status}
		}
		return rep, err
	case DispositionNoop:
		// Reported as SUCCEEDED (exit 0) with noChange: the consumers of the result file know no other word.
		return Report{SchemaVersion: 1, Result: string(model.OpSucceeded), NoChange: true, OperationID: opIDOf(s.Op.SK), TraceID: traceID, ExitCode: ExitOK}, nil
	case DispositionFailed:
		rep = Report{SchemaVersion: 1, Result: string(model.OpFailed), FailReason: string(s.Op.FailReason), FailedStep: s.Op.FailedStep,
			OperationID: opIDOf(s.Op.SK), TraceID: traceID, ExitCode: ExitFailed}
		err = &OperationFailedError{OpID: opIDOf(s.Op.SK), Reason: s.Op.FailReason, Step: s.Op.FailedStep}
		return rep, err
	case DispositionResume:
		rep = reportOfStatus(s.Op.Status, s.Op.BlockReason, s.Op.SK, traceID)
		if rep.ExitCode == ExitOK {
			rep.ExitCode = ExitInProgress
		}
		return rep, fmt.Errorf("%w (operation %s is %s)", ErrResumeRequired, opIDOf(s.Op.SK), s.Op.Status)
	}
	res, err := s.Execute()
	return reportOfError(err, res, traceID), err
}

func opIDOf(sk string) string { return sk[len(model.OpSK("")):] }

func reportOfStatus(status model.OpStatus, reason model.BlockReason, sk, traceID string) Report {
	rep := Report{SchemaVersion: 1, Result: string(status), Reason: string(reason), OperationID: opIDOf(sk), TraceID: traceID, ExitCode: ExitCodeOf(status)}
	if rep.ExitCode == ExitInProgress {
		rep.Result = "IN_PROGRESS"
	}
	if status == model.OpNoop {
		rep.Result, rep.NoChange = string(model.OpSucceeded), true
	}
	return rep
}

// reportOfError is the Report of a run that ended with err (nil: it closed).
func reportOfError(err error, res *Result, traceID string) Report {
	rep := Report{SchemaVersion: 1, TraceID: traceID}
	if res != nil {
		rep.OperationID, rep.Warnings, rep.ClosedGeneration, rep.Measurements, rep.Functions = res.OpID, res.Warnings, res.ClosedGeneration, res.Measurements, res.Functions
	}
	var blocked *BlockedError
	var rolled *RolledBackError
	var failed *OperationFailedError
	var busy *BusyError
	var pkg *PackageError
	switch {
	case err == nil:
		rep.Result, rep.ExitCode = string(model.OpSucceeded), ExitOK
	case errors.As(err, &failed):
		rep.Result, rep.FailReason, rep.FailedStep, rep.OperationID, rep.ExitCode = string(model.OpFailed), string(failed.Reason), failed.Step, failed.OpID, ExitFailed
		if res != nil {
			rep.Warnings, rep.Measurements = res.Warnings, res.Measurements
		}
	case errors.As(err, &rolled):
		rep.Result, rep.OperationID, rep.ExitCode = string(model.OpRolledBack), rolled.OpID, ExitNotDeployed
		if res != nil {
			rep.PreviousCommit, rep.PreviousVersion, rep.RollbackStartedAt, rep.RollbackFinishedAt = res.PreviousCommit, res.PreviousVersion, res.RollbackStartedAt, res.RollbackFinishedAt
		}
	case errors.As(err, &blocked):
		rep.Result, rep.Reason, rep.OperationID, rep.ExitCode = string(model.OpBlocked), string(blocked.Reason), blocked.OpID, ExitBlocked
	case res != nil && res.OpID != "":
		// The block could not be written (the lease is gone): the operation is open.
		rep.Result, rep.Reason, rep.ExitCode = "IN_PROGRESS", string(res.BlockReason), ExitInProgress
	case errors.As(err, &busy):
		rep.Result, rep.OperationID, rep.ExitCode = "BUSY", busy.OpID, ExitBusy
	case errors.Is(err, ErrOnboardBusy):
		// The loser of two first deploys of a service: same answer as a busy STATE (exit 5).
		rep.Result, rep.ExitCode = "BUSY", ExitBusy
	case errors.Is(err, ErrServiceBlocked):
		var sb *ServiceBlockedError
		rep.Result, rep.ExitCode = string(model.OpBlocked), ExitBlocked
		if errors.As(err, &sb) {
			rep.OperationID = sb.OpID
		}
	case errors.As(err, &pkg):
		rep.Result, rep.Reason, rep.ExitCode = "FAILED", string(pkg.Reason), ExitFailed
	default:
		rep.Result, rep.ExitCode = "FAILED", ExitFailed
	}
	return rep
}

// ReportOfError is the Report of a run that ended with err before or without a Result (see Deploy).
func ReportOfError(err error, res *Result, traceID string) Report {
	return reportOfError(err, res, traceID)
}

// SupersededReport is the Report of a deploy that did nothing because a newer commit (or the same one) is live: SUCCEEDED, no
// change, exit 0.
func SupersededReport(liveSHA string) Report {
	return Report{SchemaVersion: 1, Result: string(model.OpSucceeded), NoChange: true, SupersededBy: liveSHA, ExitCode: ExitOK}
}
