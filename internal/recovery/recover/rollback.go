package recover

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of `rollback` (R4). Test them with errors.Is / errors.As.
var (
	// ErrRollbackInput: the request is incomplete. Nothing was read.
	ErrRollbackInput = errors.New("recover: invalid rollback request")
	// ErrNothingToRollback: the service has no open operation (or it is an
	// onboarding that died, which resume finishes).
	ErrNothingToRollback = errors.New("recover: nothing to roll back")
	// ErrRollbackFinal: the operation is already final (DONE, ROLLED_BACK,
	// CANCELLED, ADOPTED or FAILED). *FinalOpError says which.
	ErrRollbackFinal = errors.New("recover: the operation is already closed")
	// ErrRollbackNotDeploy: the open operation is not a deploy.
	ErrRollbackNotDeploy = errors.New("recover: only a deploy can be rolled back")
	// ErrRollbackStale: the service moved to another generation since the operation
	// started, so the baseline the rollback would go back to is no longer the last good
	// state. Use adopt.
	ErrRollbackStale = errors.New("recover: the operation started from an older generation")
	// ErrRollbackIrreversible: the deploy confirmed a step that cannot be undone
	// (a deleted function). Nothing was changed; --accept-irreversible says the
	// operator knows. *IrreversibleError lists what.
	ErrRollbackIrreversible = errors.New("recover: the deploy did something that cannot be undone")
	// ErrRollbackPending: the last step of the ledger is INTENT or UNKNOWN and
	// rollback cannot read AWS for that kind of step (its desired value does not
	// name what it touched). Nothing was changed; resume resolves it.
	ErrRollbackPending = errors.New("recover: a pending step cannot be resolved by rollback")
	// ErrRollbackBlocked: the rollback could not finish and the service is
	// BLOCKED again with a reason. *RollbackBlockedError carries it.
	ErrRollbackBlocked = errors.New("recover: rollback blocked")
	// ErrRollbackUnhealthy: the rollback CLOSED (ROLLED_BACK) but at least one restored function
	// failed its healthcheck. Informative: no alias was moved again. *UnhealthyError lists them.
	ErrRollbackUnhealthy = errors.New("recover: rolled back, but a restored function is unhealthy")
	// ErrRollbackBusy: another process holds the service and it is not expired.
	// Wraps the takeover error (ErrLeaseNotExpired, ErrRunStillActive...).
	ErrRollbackBusy = errors.New("recover: the service is busy")
)

// FinalOpError says which status closed the operation. For FAILED (contract-12)
// the message says there was no traffic change, so there is nothing to revert.
type FinalOpError struct {
	OpID   string
	Status model.OpStatus
}

// Error implements error.
func (e *FinalOpError) Error() string {
	if e.Status == model.OpFailed {
		return fmt.Sprintf("%v: operation %s ended FAILED without changing traffic (no alias moved), so there is nothing to roll back; the service is free: run a new deploy", ErrRollbackFinal, e.OpID)
	}
	return fmt.Sprintf("%v: operation %s is already %s", ErrRollbackFinal, e.OpID, e.Status)
}

// Is makes errors.Is(err, ErrRollbackFinal) true.
func (e *FinalOpError) Is(t error) bool { return t == ErrRollbackFinal }

// IrreversibleError lists the confirmed steps that rollback cannot undo.
type IrreversibleError struct {
	OpID      string
	Functions []string // functions the deploy deleted
}

// Error implements error.
func (e *IrreversibleError) Error() string {
	return fmt.Sprintf("%v: operation %s deleted %s, which cannot come back; rollback restores everything else. Run it again with --accept-irreversible to go on",
		ErrRollbackIrreversible, e.OpID, strings.Join(e.Functions, ", "))
}

// Is makes errors.Is(err, ErrRollbackIrreversible) true.
func (e *IrreversibleError) Is(t error) bool { return t == ErrRollbackIrreversible }

// UnhealthyError is ErrRollbackUnhealthy with the functions that failed their healthcheck.
type UnhealthyError struct {
	OpID      string
	Functions []string // "function: reason"
}

// Error implements error.
func (e *UnhealthyError) Error() string {
	return fmt.Sprintf("%v: operation %s is ROLLED_BACK and every alias is back on its previous version, but the healthcheck failed for %s; nothing was moved again",
		ErrRollbackUnhealthy, e.OpID, strings.Join(e.Functions, "; "))
}

// Is makes errors.Is(err, ErrRollbackUnhealthy) true.
func (e *UnhealthyError) Is(t error) bool { return t == ErrRollbackUnhealthy }

// RollbackBlockedError is the service BLOCKED again after the rollback went as
// far as it could. Restored says which functions came back.
type RollbackBlockedError struct {
	OpID   string
	Reason model.BlockReason
	Step   int64
	Cause  error
}

// Error implements error.
func (e *RollbackBlockedError) Error() string {
	return fmt.Sprintf("%v: operation %s is BLOCKED (%s, step %d): %v", ErrRollbackBlocked, e.OpID, e.Reason, e.Step, e.Cause)
}

// Is makes errors.Is(err, ErrRollbackBlocked) true.
func (e *RollbackBlockedError) Is(t error) bool { return t == ErrRollbackBlocked }

// Unwrap exposes the cause.
func (e *RollbackBlockedError) Unwrap() error { return e.Cause }

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrRollbackInput):
			return telemetry.ClassValidation, true
		case errors.Is(err, ErrNothingToRollback):
			return telemetry.ClassNotFound, true
		case errors.Is(err, ErrRollbackFinal), errors.Is(err, ErrRollbackNotDeploy), errors.Is(err, ErrRollbackStale), errors.Is(err, ErrRollbackIrreversible),
			errors.Is(err, ErrRollbackPending), errors.Is(err, ErrRollbackBusy), errors.Is(err, ErrRollbackUnhealthy):
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}

// RollbackClients are the AWS clients of a rollback: the subset of the clients
// of a deploy that undoes things. Lambda is required. The mutating client must
// be built with RetryMaxAttempts=1 (the engine owns the retries); Reader is the
// one with the SDK retryer (nil: Lambda). API and APIPerms are only needed when
// the deploy reconciled an HTTP API. IAM has no client here: permissions stay (SPEC).
type RollbackClients struct {
	Lambda    awsapi.Lambda
	Reader    awsapi.LambdaReader
	Invoker   awsapi.LambdaInvoker
	Metrics   alias.Metrics
	Aliases   awsapi.LambdaAliasLister
	Lifecycle lifecycle.TriggerLister
	// Triggers undoes the event source mapping changes a deploy recorded (disable the created, restore the updated). nil: the
	// mappings are not undone and rollback says so.
	Triggers triggers.MappingAPI
	API      apiv2.APIGatewayV2
	APIPerms apiv2.LambdaPermissions
}

func (c RollbackClients) reader() awsapi.LambdaReader {
	if c.Reader != nil {
		return c.Reader
	}
	return c.Lambda
}

// RollbackDeps are the collaborators of Rollback, injectable so tests need no AWS.
type RollbackDeps struct {
	Store    *store.Store
	Baseline baseline.Baseline
	GitHub   awsapi.GitHub
	Clients  RollbackClients
	// Clock is the clock of the engine and of the waits (default engine.RealClock).
	Clock engine.Clock
	// Sleep waits between renewals of the lease (default: a real, context-aware
	// sleep). A test that must not renew gives one that waits for ctx.
	Sleep func(ctx context.Context, d time.Duration) error
	// PollEvery and WaitMax bound takeover's wait for a canceled run (0: the defaults).
	PollEvery, WaitMax time.Duration
	// TakeoverSleep replaces takeover's sleep (tests).
	TakeoverSleep func(ctx context.Context, d time.Duration) error
	// Observe reads AWS for the observation that becomes the new baseline (default: observe.Observe over the
	// Reader). It is the seam run.Deps.Observe is for the deploy: a test whose fake reports less than AWS does
	// gives the SAME function to the deploy and to this, so both write comparable baselines.
	Observe func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error)
}

func (d RollbackDeps) observeFn() func(context.Context, string, []observe.Target) (model.Snapshot, error) {
	if d.Observe != nil {
		return d.Observe
	}
	return func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		return observe.Observe(ctx, d.Clients.reader(), aliasName, targets)
	}
}

func (d RollbackDeps) clock() engine.Clock {
	if d.Clock != nil {
		return d.Clock
	}
	return engine.RealClock{}
}

func (d RollbackDeps) sleep(ctx context.Context, dur time.Duration) error {
	if d.Sleep != nil {
		return d.Sleep(ctx, dur)
	}
	return sleepCtx(ctx, dur)
}

// RollbackInput is one `rollback`.
type RollbackInput struct {
	Service, Stage, Account, Region string
	// Repo is "owner/name", the GitHub repository of the run that holds the lease
	// (takeover asks GitHub about it).
	Repo string
	// Owner is the identity of this process in the lease (store.NewOwner).
	Owner store.Owner
	// Alias is the production alias (default "live").
	Alias string
	// FunctionHealth is the configured healthcheck of each function, by function NAME, as the
	// deploy computes it (X6 Params.Health). A function with no entry or with Enabled=false has
	// none configured: it is restored and a warning says so. Rollback invents no payload.
	FunctionHealth map[string]alias.Health
	// SkipHealthcheck turns the informative healthcheck off (emergencies). Nothing is invoked.
	SkipHealthcheck bool
	// AcceptIrreversible lets the rollback go on although the deploy deleted
	// functions (they cannot come back).
	AcceptIrreversible bool
	// Concurrency bounds the pool that resolves the pending steps and restores the aliases (0: 10, at most 25).
	Concurrency int
	// Actor is who runs the rollback (run.DeployActor); it is recorded as the rolledBackBy of the operation it closes. Optional.
	Actor string
}

func (in RollbackInput) validate() error {
	switch {
	case in.Service == "" || in.Stage == "" || in.Account == "" || in.Region == "":
		return fmt.Errorf("%w: service, stage, account and region are required", ErrRollbackInput)
	case in.Owner.Name == "" || in.Owner.RunID == "":
		return fmt.Errorf("%w: a lease owner is required (store.NewOwner)", ErrRollbackInput)
	case !ValidRepo(in.Repo):
		return fmt.Errorf("%w: the GitHub repository must be owner/name", ErrRollbackInput)
	}
	return nil
}

func (in RollbackInput) aliasName() string {
	if in.Alias == "" {
		return lifecycle.DefaultAlias
	}
	return in.Alias
}

// RollbackResult says what rollback did.
type RollbackResult struct {
	OpID string
	// Status is ROLLED_BACK when it closed.
	Status           model.OpStatus
	ClosedGeneration int64
	// Resumed is true when the operation was already rolling back (a rollback that
	// was cut) and this run finished it.
	Resumed bool
	// Restored lists the functions whose alias this run put back (or found back).
	Restored []string
	// Deleted lists the functions created by the deploy that this run deleted.
	Deleted []string
	// Warnings are the things rollback does not undo (SPEC): say them to the operator.
	Warnings []string
	// Unhealthy lists, as "function: reason", the restored functions whose healthcheck failed.
	// The rollback still closed ROLLED_BACK and nothing was moved again (informative only).
	Unhealthy []string
	// BlockReason and BlockStep are set when the result is a block.
	BlockReason model.BlockReason
	BlockStep   int64
}
