package recover

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The policy of `resume` that does not need AWS: which operations can be resumed,
// how an interrupted onboarding is recognised, and the takeover that resume does
// inside its own process (with the recovery.takeover span and the takeover event,
// which CONTRACTS assigns to R3). What resume then DOES (rebuild the plan, resolve
// the step a cut left pending, finish) needs the plan and the steps of package run,
// which imports this package; it lives in run/resume*.go.

// Errors of the resume policy. All work with errors.Is and are class conflict.
var (
	// ErrNothingToResume: the service is free, or its operation already ended.
	ErrNothingToResume = errors.New("recover: nothing to resume")
	// ErrResumeOfFailedOp: the operation ended FAILED (contract-12). FAILED is final:
	// nothing changed in traffic and the service was released, so there is nothing to
	// continue; the way to try again is a NEW request id.
	ErrResumeOfFailedOp = errors.New("recover: a FAILED operation is final and cannot be resumed")
	// ErrResumeNotForward: the operation is rolling back; `rollback` (R4) resumes it.
	ErrResumeNotForward = errors.New("recover: the operation is rolling back, resume only continues a forward deploy")
	// ErrResumeNoPlan: the operation was blocked before its plan was completed (it has no FUNCTION rows: a drift,
	// an unsupported change or a failed check stopped it before any step), so there is nothing to continue and the block
	// reason (for example DRIFT) must not be overwritten or worked around.
	ErrResumeNoPlan = errors.New("recover: the operation never completed its plan")
	// ErrResumeNotDeploy: only a deploy can be resumed (an adopt or an onboarding is not).
	ErrResumeNotDeploy = errors.New("recover: only a deploy can be resumed")
	// ErrResumeWrongRelease: resume runs from another commit than the one that created the operation, or the operation
	// recorded none (CONTRACTS, "Op release SHA").
	ErrResumeWrongRelease = errors.New("recover: resume must run from the commit that created the operation")
)

// ResumeRefusalError carries why resume refused an operation, with what a person
// needs to act. It never carries an environment value.
type ResumeRefusalError struct {
	Err         error // one of the errors above
	OpID        string
	Status      model.OpStatus
	Kind        model.OpKind
	FailReason  model.FailReason  // FAILED operations
	FailedStep  int64             // FAILED operations (0: none)
	BlockReason model.BlockReason // ErrResumeNoPlan: why it is blocked (kept as it is)
}

// RefuseNoPlan is the refusal for an operation that has no FUNCTION rows. Nothing is written.
func RefuseNoPlan(opID string, op model.Op) error {
	return &ResumeRefusalError{Err: ErrResumeNoPlan, OpID: opID, Status: op.Status, BlockReason: op.BlockReason}
}

// Error implements error.
func (e *ResumeRefusalError) Error() string {
	switch {
	case errors.Is(e.Err, ErrResumeOfFailedOp):
		return fmt.Sprintf("%v: operation %s ended FAILED (%s, step %d). No traffic changed and the service is free. "+
			"A failed deploy is not resumed: run the deploy again with a NEW request id", e.Err, e.OpID, e.FailReason, e.FailedStep)
	case errors.Is(e.Err, ErrResumeNotForward):
		return fmt.Sprintf("%v: operation %s is %s; use `draft-deploy rollback` to continue it", e.Err, e.OpID, e.Status)
	case errors.Is(e.Err, ErrResumeNoPlan):
		return fmt.Sprintf("%v: operation %s is %s (%s) and stopped before any step ran, so there is nothing to continue and nothing changed. "+
			"Run the deploy again with a NEW request id (after fixing the cause), or `adopt` with a reason if AWS is the state to keep", e.Err, e.OpID, e.Status, e.BlockReason)
	case errors.Is(e.Err, ErrResumeNotDeploy) && e.Kind == model.OpKindRevert:
		return fmt.Sprintf("%v: operation %s is a %s revert; run `draft-deploy revert` again for the same service and stage to finish it (it takes the lease over, continues the target it recorded and moves nothing twice)", e.Err, e.OpID, e.Status)
	case e.OpID != "":
		return fmt.Sprintf("%v: operation %s is %s", e.Err, e.OpID, e.Status)
	}
	return e.Err.Error()
}

// Unwrap lets errors.Is match the sentinel.
func (e *ResumeRefusalError) Unwrap() error { return e.Err }

// CheckResume says whether the active operation of the service can be resumed. op is
// the OP row STATE points at (the zero value when there is none). It writes nothing
// and reads nothing: the caller read both rows.
func CheckResume(state model.State, op model.Op) error {
	opID := state.ActiveOperationID
	refuse := func(sentinel error) error {
		return &ResumeRefusalError{Err: sentinel, OpID: opID, Status: op.Status, Kind: op.Kind, FailReason: op.FailReason, FailedStep: op.FailedStep}
	}
	switch {
	case opID == "" || state.Availability == model.AvailabilityAvailable:
		return fmt.Errorf("%w: the service is %s and has no open operation", ErrNothingToResume, state.Availability)
	case op.Status == model.OpFailed:
		return refuse(ErrResumeOfFailedOp)
	case op.Status.IsFinal():
		return refuse(ErrNothingToResume)
	case op.Kind != model.OpKindDeploy:
		return refuse(ErrResumeNotDeploy)
	case op.Direction == model.DirectionRollback || op.Status == model.OpRollingBack:
		return refuse(ErrResumeNotForward)
	}
	return nil
}

// CheckRelease is the rule of CONTRACTS, "Op release SHA": resume applies the policy of the checkout it runs from (IAM,
// HTTP API, healthchecks, rollout flags) over the package the operation pinned, so it runs only from the commit that
// created the operation. The caller compares sha, the GITHUB_SHA of this process, with Op.ReleaseSHA, which the deploy
// wrote once when it reserved the service and nothing ever changes.
//
// It must be called before ANY write, before the lease is taken and before any AWS call: a refusal changes nothing. The
// message says FROM WHICH commit to run it (the operation's; a commit SHA is not a secret). An operation with no recorded
// commit (created before the field existed) has no commit to run from and no fallback: it cannot be resumed, and the way
// out is `rollback` or `adopt`. An interrupted onboarding has no OP row, so it is not checked (the caller never gets here).
func CheckRelease(op model.Op, sha string) error {
	switch {
	case op.ReleaseSHA == "":
		return fmt.Errorf("%w: the operation has no recorded commit (releaseSha is empty), so it cannot be resumed from any checkout. "+
			"Use `draft-deploy rollback` to put the previous version back, or `draft-deploy adopt` after checking AWS", ErrResumeWrongRelease)
	case sha != op.ReleaseSHA:
		running := sha
		if running == "" {
			running = "(GITHUB_SHA is not set)"
		}
		return fmt.Errorf("%w: this operation was created from commit %s and resume is running from commit %s; run resume from commit %s "+
			"(the workflow must check it out). Nothing was written. If that commit cannot be run, use `draft-deploy rollback` or `draft-deploy adopt`",
			ErrResumeWrongRelease, op.ReleaseSHA, running, op.ReleaseSHA)
	}
	return nil
}

// RefuseFinalOp is the refusal for an operation that is already final, found through
// a request id (the REQUEST row points at it; STATE no longer does).
func RefuseFinalOp(opID string, op model.Op) error {
	if op.Status == model.OpFailed {
		return &ResumeRefusalError{Err: ErrResumeOfFailedOp, OpID: opID, Status: op.Status, FailReason: op.FailReason, FailedStep: op.FailedStep}
	}
	return &ResumeRefusalError{Err: ErrNothingToResume, OpID: opID, Status: op.Status}
}

// PackageHashOf reads the package hash out of OP.packageRef
// (s3://<bucket>/packages/<service>/<stage>/<hash>/manifest.json). Resume uses the
// package the operation started with, never another one.
func PackageHashOf(ref string) (string, error) {
	hash := path.Base(path.Dir(ref))
	if ref == "" || hash == "." || hash == "/" || strings.TrimSpace(hash) == "" {
		return "", fmt.Errorf("%w: the operation has no usable package reference (%q)", ErrNothingToResume, ref)
	}
	return hash, nil
}

// OnboardingReader is what the detection of an interrupted onboarding reads.
type OnboardingReader interface {
	GetOp(ctx context.Context, pk, opID string) (model.Op, error)
}

// IsInterruptedOnboarding recognises the first deploy of a service that died after
// reserving it (CONTRACTS, "Onboarding interrumpido", row CH-04.10): STATE is BUSY or
// BLOCKED, generation 0, and the OP it points at (op-0) has no row. It is the same
// criterion `status` uses to print "interrupted".
func IsInterruptedOnboarding(ctx context.Context, st OnboardingReader, state model.State) (bool, error) {
	if state.ActiveOperationID == "" || !statusInterruptedOnboarding(state) {
		return false, nil
	}
	_, err := st.GetOp(ctx, state.PK, state.ActiveOperationID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("resume: read op %s: %w", state.ActiveOperationID, err)
	}
	return false, nil
}

// ResumeTakeover takes the turn for a resume: Takeover (R2) inside the recovery.takeover
// span, plus the takeover event. onboarding selects the takeover of an interrupted
// onboarding, whose OP row does not exist (TakeoverOnboarding). The event carries the run
// that lost the lease (the one GitHub confirmed ended) and the new lease epoch; a replay
// of an earlier attempt of this same process emits no event.
func ResumeTakeover(ctx context.Context, st TakeoverStore, gh awsapi.GitHub, in TakeoverInput, onboarding bool) (res TakeoverResult, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanTakeover)
	defer telemetry.EndWith(end, &err)()
	if onboarding {
		res, err = TakeoverOnboarding(ctx, st, gh, in)
	} else {
		res, err = Takeover(ctx, st, gh, in)
	}
	if err == nil && !res.Replayed && res.Lease != nil {
		telemetry.Event(ctx, telemetry.EventTakeover, telemetry.LeaseInfo{HolderRunID: res.PreviousRunID, Epoch: res.Lease.Epoch})
	}
	return res, err
}

// TakeoverOnboarding is Takeover for an interrupted onboarding: STATE is BUSY or BLOCKED at
// generation 0 and OP#op-0 does not exist, so there is no OP to move to RECONCILING and no
// step to record. The proof is the same (the lease expired, GitHub says the run ended, it is
// not this process's own run) and so is the write: store.TakeOverWrite, fenced with the
// owner and epoch that were read, epoch + 1. Of two simultaneous takeovers only one writes.
func TakeoverOnboarding(ctx context.Context, st TakeoverStore, gh awsapi.GitHub, in TakeoverInput) (TakeoverResult, error) {
	if err := validateTakeover(in); err != nil {
		return TakeoverResult{}, err
	}
	seen, err := st.GetState(ctx, in.PK)
	if err != nil {
		return TakeoverResult{}, fmt.Errorf("takeover: read state: %w", err)
	}
	if seen.LeaseOwner == in.Owner.Name && seen.LeaseRunID == in.Owner.RunID {
		l, err := st.TakeOver(ctx, in.PK, in.Owner)
		if err != nil {
			return TakeoverResult{}, fmt.Errorf("takeover: %w", err)
		}
		return TakeoverResult{Lease: l, OpID: seen.ActiveOperationID, Replayed: true}, nil
	}
	if seen.LeaseOwner == "" || seen.ActiveOperationID == "" || !statusInterruptedOnboarding(seen) {
		return TakeoverResult{}, fmt.Errorf("%w: the service is not an interrupted onboarding", ErrNothingToTakeOver)
	}
	if _, oerr := st.GetOp(ctx, in.PK, seen.ActiveOperationID); oerr == nil {
		return TakeoverResult{}, fmt.Errorf("%w: operation %s exists, it is not an interrupted onboarding", ErrNotTakeable, seen.ActiveOperationID)
	} else if !errors.Is(oerr, store.ErrNotFound) {
		return TakeoverResult{}, fmt.Errorf("takeover: read op: %w", oerr)
	}
	if left := seen.LeaseExpiresAt - st.NowMillis(); left >= 0 {
		return TakeoverResult{}, fmt.Errorf("%w: %s holds it for %d ms more", ErrLeaseNotExpired, seen.LeaseRunID, left)
	}
	if seen.LeaseRunID == in.Owner.RunID {
		return TakeoverResult{}, fmt.Errorf("%w: %s", ErrTakeoverOwnRun, seen.LeaseRunID)
	}
	canceled, err := confirmEnded(ctx, gh, in, seen.LeaseRunID)
	if err != nil {
		return TakeoverResult{}, err
	}
	take, lease, err := st.TakeOverWrite(seen, in.Owner)
	if err != nil {
		return TakeoverResult{}, fmt.Errorf("takeover: %w", err)
	}
	info, err := st.TransactInfo(ctx, take)
	annotateTakeoverDB(ctx, info, err)
	if err != nil {
		if errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) {
			return TakeoverResult{}, fmt.Errorf("%w: %w", ErrTakeoverConflict, err)
		}
		return TakeoverResult{}, fmt.Errorf("takeover: %w", err)
	}
	return TakeoverResult{
		Lease: lease, PreviousOwner: seen.LeaseOwner, PreviousRunID: seen.LeaseRunID,
		ConfirmedBy: "run " + seen.LeaseRunID + " completed", OpID: seen.ActiveOperationID, Canceled: canceled,
	}, nil
}

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrNothingToResume), errors.Is(err, ErrResumeOfFailedOp), errors.Is(err, ErrResumeNotForward), errors.Is(err, ErrResumeNotDeploy), errors.Is(err, ErrResumeNoPlan), errors.Is(err, ErrResumeWrongRelease):
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}
