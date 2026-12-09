package run

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// yieldOnInterrupt ends a run that was stopped from outside (SIGINT or SIGTERM, the work context canceled
// with no cause of ours) at a clean cut: the operation stays RUNNING forward and the reservation is let go,
// so resume or rollback take it at once instead of waiting five minutes for an expiry that proves nothing.
//
// The cut is clean only when ALL of these hold, read from the ledger with a context of its own (the work
// context is canceled):
//   - the context was canceled from outside, whatever the cause says (context.Canceled, or "interrupt signal received" from
//     signal.NotifyContext); a lost or unrenewable lease has its own cause and is not an interruption;
//   - the error that stopped the run is the cancellation itself: no step failed, no result is unknown, no
//     write was refused and no restoration is pending;
//   - nothing is in flight: no step is open in the engine and none is INTENT or UNKNOWN in the ledger, except a validation
//     (VALIDATE_STAGE, VALIDATE_SERVICE). A validation only reads CloudWatch, it changes nothing in AWS, and resume runs it again
//     whatever state its row was left in, so a signal in the hold or while validating is as clean as one between two steps;
//   - the operation is RUNNING and FORWARD.
//
// Anything else (killed in the middle of a step, a ledger that cannot be read, a failed release) returns false
// and the caller blocks the operation as it always did, with the lease kept until it expires. The release is
// fenced with this lease and conditioned on BUSY: a lease that is not ours is never touched.
func (x *executor) yieldOnInterrupt(err error) (res *Result, yielded bool, out error) {
	if why := x.cleanInterrupt(err); why != "" {
		x.declined(why)
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(x.ctx), blockTimeout)
	defer cancel()
	op, oerr := x.r.d.Store.GetOp(ctx, x.s.PK, x.opID)
	if oerr != nil || op.Status != model.OpRunning || op.Direction != model.DirectionForward {
		x.declined(fmt.Sprintf("the operation is not RUNNING forward (read: %v)", oerr))
		return nil, false, nil
	}
	rows, lerr := x.r.d.Store.ListSteps(ctx, x.s.PK, x.opID)
	if lerr != nil {
		x.declined(fmt.Sprintf("the ledger could not be read: %v", lerr))
		return nil, false, nil
	}
	for _, r := range rows {
		if (r.Status == model.StepIntent || r.Status == model.StepUnknown) && !observationOnly(r.Kind) {
			x.declined(fmt.Sprintf("step %s (%s) is %s in the ledger", r.SK, r.Kind, r.Status))
			return nil, false, nil
		}
	}
	if x.s.renewer != nil {
		x.s.renewer.Stop() // no renewal may land after the release
	}
	if yerr := x.s.Lease.Yield(ctx); yerr != nil {
		x.declined(fmt.Sprintf("the reservation could not be released: %v", yerr))
		return nil, false, nil
	}
	x.s.interrupted.Store(true)
	telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeInterrupted})
	return x.result(), true, &InterruptedError{OpID: x.opID}
}

// InterruptedError is how a run that was stopped from outside at a clean cut ends: the operation is still RUNNING and the reservation
// was released. It is not a failure (the command logs it as a warning, exit 4) and it is how errors.Is(err, context.Canceled) stays true.
type InterruptedError struct{ OpID string }

func (e *InterruptedError) Error() string {
	return fmt.Sprintf("run: interrupted between steps, operation %s is still RUNNING and the reservation was released: %v", e.OpID, context.Canceled)
}

// Unwrap makes errors.Is(err, context.Canceled) true.
func (e *InterruptedError) Unwrap() error { return context.Canceled }

// declined says why a run stopped from outside was not released, so that the log of a blocked cancel is not a mystery. Only when the
// work context was canceled: any other failure is not an interruption.
func (x *executor) declined(why string) {
	if x.ctx.Err() != nil {
		x.warn("interrupted, but not at a clean cut, so the operation is blocked and the reservation kept: " + strings.Join(strings.Fields(why), " "))
	}
}

// cleanInterrupt returns "" when the cut is clean, else why it is not.
func (x *executor) cleanInterrupt(err error) string {
	// The cause of a stop from outside is whatever the parent canceled with: context.Canceled for a plain cancel, but "interrupt signal
	// received" for the signal.NotifyContext of main.go. Only the causes of our own (a lease lost or not renewable) are not an
	// interruption.
	cause := context.Cause(x.ctx)
	if x.ctx.Err() != context.Canceled || !errors.Is(err, context.Canceled) ||
		errors.Is(cause, ErrRenewalFailed) || errors.Is(cause, store.ErrLeaseLost) || errors.Is(cause, store.ErrLeaseExpired) || errors.Is(cause, store.ErrLeaseTooShort) {
		return fmt.Sprintf("the cause is not a stop from outside (context: %v, cause: %v, error: %v)", x.ctx.Err(), cause, err)
	}
	var (
		unknown *engine.UnknownError
		failed  *engine.StepFailedError
		write   *engine.WriteError
		restore *RestoreError
	)
	if errors.As(err, &unknown) || errors.As(err, &failed) || errors.As(err, &write) || errors.As(err, &restore) ||
		errors.Is(err, engine.ErrResultUnknown) || errors.Is(err, store.ErrLeaseLost) || errors.Is(err, ErrRenewalFailed) {
		return fmt.Sprintf("a step failed or its result is unknown: %v", err)
	}
	for _, open := range x.kit.Engine.Open() {
		if !observationOnly(open.Kind) {
			return fmt.Sprintf("step %d (%s) is %s in the engine", stepSeq(open), open.Kind, open.Status)
		}
	}
	return ""
}

// observationOnly says whether a step that was cut cannot have changed anything in AWS: the validations read the metrics and
// the resume of an operation runs them again (resume_exec.go).
func observationOnly(k model.StepKind) bool {
	return k == model.StepValidateStage || k == model.StepValidateService
}
