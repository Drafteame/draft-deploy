package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

type outcome int

const (
	outcomeConfirmed outcome = iota
	outcomeFailed            // AWS rejected the call (or the retries ran out): nothing was applied
	outcomeUnknown           // AWS may have applied it
)

// outcomeOf decides what a finished call means. Ambiguous is the safe side: an
// error nobody can classify is UNKNOWN (verify reads AWS), never FAILED, because
// a wrong FAILED would roll back a change that AWS applied.
func outcomeOf(err error) outcome {
	if err == nil {
		return outcomeConfirmed
	}
	if errors.Is(err, ErrRetriesExhausted) || isPrecondition(err) {
		return outcomeFailed
	}
	switch telemetry.ClassifyError(err) {
	case telemetry.ClassValidation, telemetry.ClassPermission, telemetry.ClassNotFound, telemetry.ClassConditionalFailed,
		telemetry.ClassThrottle, telemetry.ClassConflict:
		return outcomeFailed
	}
	return outcomeUnknown
}

// isPrecondition: 412, the RevisionId the call carried is stale. Repeating the
// same call with the same RevisionId cannot succeed, so it is never retried.
func isPrecondition(err error) bool {
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "PreconditionFailedException", "PreconditionFailed":
			return true
		}
	}
	var st interface{ HTTPStatusCode() int }
	return errors.As(err, &st) && st.HTTPStatusCode() == 412
}

// maybeApplied: the error says "rejected", but the premise "so nothing was
// applied" can be false when the client retried inside (an earlier internal
// attempt applied the change and a later one got a conflict or throttling), or
// when the RevisionId is stale because our own earlier attempt moved it.
func maybeApplied(err error) bool { return errors.Is(err, ErrRetriesExhausted) || isPrecondition(err) }

// retryableCall: AWS certainly did not apply the call (throttling, or a busy
// function; see maybeApplied for the premise). A 412 is not retried.
func retryableCall(err error) bool {
	var ge *guardError
	if asGuard(err, &ge) || isPrecondition(err) {
		return false
	}
	switch telemetry.ClassifyError(err) {
	case telemetry.ClassThrottle, telemetry.ClassConflict:
		return true
	}
	return false
}

// RetryableWrite says whether a failed DynamoDB write may be sent again as it is: throttling, a conflict, a timeout,
// a 5xx or a lost response. The store's own-write rule resolves a resend of a write that had landed, so it is safe.
// A lost lease and a condition that failed (and is not our own write) are final.
func RetryableWrite(err error) bool { return retryableWrite(err) }

// retryableWrite: a DynamoDB write that may be repeated as it is, because the
// store's own-write rule resolves a lost response.
func retryableWrite(err error) bool {
	if errors.Is(err, store.ErrLeaseLost) || errors.Is(err, store.ErrConditionFailed) {
		return false
	}
	switch telemetry.ClassifyError(err) {
	case telemetry.ClassThrottle, telemetry.ClassConflict, telemetry.ClassTimeout, telemetry.ClassServer5xx, telemetry.ClassLostResponse:
		return true
	}
	return false
}

func asGuard(err error, target **guardError) bool { return errors.As(err, target) }

// retrying runs op under the retry policy, counting and announcing each retry on
// the step span (events retry and throttled).
//
// kind is the sentinel of an exhausted policy: ErrRetriesExhausted for the AWS call
// (the step is FAILED, or verified first), ErrWriteRetriesExhausted for a
// DynamoDB write (the step stays as it was). Only AWS throttling counts in
// step.throttled.count and the throttled event; a DynamoDB throttle is only in
// step.retry.count.
func (e *Engine) retrying(ctx context.Context, st *stepState, kind error, retryable func(error) bool, op func() error) error {
	attempt := 0
	return e.cfg.Retry.run(ctx, e.cfg.Clock, func() error {
		attempt++
		err := op()
		var ge *guardError
		if err != nil && kind == ErrRetriesExhausted && !asGuard(err, &ge) && telemetry.ClassifyError(err) == telemetry.ClassThrottle {
			st.res.ThrottledCount++
			telemetry.Event(st.sctx, telemetry.EventThrottled, telemetry.Attempt(int64(attempt)), telemetry.ErrorClassOf(err))
		}
		return err
	}, kind, retryable, func(failed int, wait time.Duration, err error) {
		st.res.RetryCount++
		st.res.Backoff += wait.Milliseconds()
		telemetry.Event(st.sctx, telemetry.EventRetry, telemetry.Attempt(int64(failed)), telemetry.BackoffMS(wait.Milliseconds()), telemetry.ErrorClassOf(err))
	})
}

// call runs the AWS call with Guard right before it on every attempt. Nothing
// else happens between the Guard and the call (rule 5).
func (e *Engine) call(sctx context.Context, st *stepState, spec Spec) (string, error) {
	var result string
	// One waiting budget for the whole call chain: these retries and the retries of the reads inside Call.
	sctx = ratelimit.WithBudget(sctx, ratelimit.DefaultWaitCap)
	err := e.retrying(sctx, st, ErrRetriesExhausted, retryableCall, func() error {
		if gerr := e.cfg.Lease.Guard(); gerr != nil {
			return &guardError{err: gerr}
		}
		st.res.Attempts++
		r, cerr := spec.Call(sctx)
		result = r
		return cerr
	})
	if err != nil {
		return "", err
	}
	return result, nil
}

// GuardCall is Lease.Guard for a step that makes more than one AWS call inside its
// Spec.Call (a bounded re-read and resend): rule 5 wants a Guard right before each
// of them, and the engine only runs one before Call. A refusal has the meaning of the
// engine's own: AWS was not called by this attempt and the step stays INTENT. Return
// it from Call as it is.
func (e *Engine) GuardCall() error {
	if gerr := e.cfg.Lease.Guard(); gerr != nil {
		return &guardError{err: gerr}
	}
	return nil
}

// persist writes one row change in its own phase span, with retries, and
// annotates the span with what the write did.
func (e *Engine) persist(sctx context.Context, st *stepState, phase telemetry.PhaseName, w store.Write) (err error) {
	pctx, end := telemetry.Phase(sctx, phase)
	defer telemetry.EndWith(end, &err)()
	var info store.WriteInfo
	err = e.retrying(st.sctx, st, ErrWriteRetriesExhausted, retryableWrite, func() error {
		var werr error
		info, werr = e.cfg.Lease.TransactInfo(pctx, w)
		return werr
	})
	annotateDB(pctx, info, err)
	if err != nil {
		err = &WriteError{Seq: st.seq, Intent: phase == telemetry.PhaseIntent, Err: err}
	}
	return err
}

// annotateDB writes DBInfo for a write that was sent. db.condition_failed is
// true for a refused write and for an own replay.
func annotateDB(ctx context.Context, info store.WriteInfo, err error) {
	if info.Items == 0 {
		return // refused before reaching DynamoDB
	}
	failed := errors.Is(err, store.ErrConditionFailed) || errors.Is(err, store.ErrTransactionCanceled) || info.OwnReplay
	telemetry.Annotate(ctx, telemetry.DBInfo{ConditionFailed: failed, OwnWrite: info.OwnReplay, TransactionItems: int64(info.Items)})
}

// close moves the step of st (the last one of its lane) to status (INTENT or UNKNOWN to UNKNOWN, CONFIRMED or
// FAILED). The condition "status is still what we read" keeps a closed step from
// ever being modified.
func (e *Engine) close(sctx context.Context, st *stepState, status model.StepStatus, result string) error {
	cur := st.row
	if !cur.Status.CanTransitionTo(status) {
		return fmt.Errorf("%w: step %d cannot go from %s to %s", ErrInvalidSpec, st.seq, cur.Status, status)
	}
	changes := []store.Change{store.Set("status", status)}
	if result != "" {
		changes = append(changes, store.Set("result", result))
	}
	var confirmedAt int64
	if status == model.StepConfirmed {
		confirmedAt = e.cfg.Clock.Now().UnixMilli()
		changes = append(changes, store.Set("confirmedAt", confirmedAt))
	}
	w := store.UpdateRow(cur.Key, cur.Revision, changes, store.Eq("status", cur.Status))
	if err := e.persist(sctx, st, telemetry.PhaseConfirm, w); err != nil {
		return err
	}
	cur.Status, cur.Revision, cur.ConfirmedAt = status, cur.Revision+1, confirmedAt
	if result != "" {
		cur.Result = result
	}
	st.row = cur
	e.record(cur, st.seq)
	st.res.Status, st.res.Result = status, cur.Result
	return nil
}

// verify reads AWS and closes the pending step: applied is CONFIRMED, not
// applied is FAILED. A guard refusal or a failed read leaves the step as it is.
// cause is what the ambiguous call answered, if there was one.
func (e *Engine) verify(sctx context.Context, st *stepState, fn VerifyFunc, cause error) (err error) {
	vctx, end := telemetry.Phase(sctx, telemetry.PhaseVerify)
	defer telemetry.EndWith(end, &err)()
	if gerr := e.cfg.Lease.Guard(); gerr != nil { // rule 5: right before the read of AWS
		return gerr
	}
	applied, result, verr := fn(vctx)
	if verr != nil {
		return &UnknownError{Seq: st.seq, Err: verr}
	}
	if !applied {
		if cerr := e.close(sctx, st, model.StepFailed, ""); cerr != nil {
			return cerr
		}
		return &StepFailedError{Seq: st.seq, Err: errors.Join(ErrNotApplied, cause)}
	}
	st.res.AlreadyApplied = true
	telemetry.Event(vctx, telemetry.EventVerifyAlreadyDone, telemetry.StepResult{AlreadyApplied: true})
	return e.close(sctx, st, model.StepConfirmed, result)
}
