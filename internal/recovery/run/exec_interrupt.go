package run

import (
	"context"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// yieldOnInterrupt ends a run that was stopped from outside (SIGINT or SIGTERM, the work context canceled
// with no cause of ours) at a clean cut: the operation stays RUNNING forward and the reservation is let go,
// so resume or rollback take it at once instead of waiting five minutes for an expiry that proves nothing.
//
// The cut is clean only when ALL of these hold, read from the ledger with a context of its own (the work
// context is canceled):
//   - the cause of the cancellation is a plain context.Canceled (a lost or unrenewable lease has its own cause);
//   - the error that stopped the run is the cancellation itself: no step failed, no result is unknown, no
//     write was refused and no restoration is pending;
//   - the engine has no step open and the ledger has no step in INTENT or UNKNOWN (nothing in flight);
//   - the operation is RUNNING and FORWARD.
//
// Anything else (killed in the middle of a step, a ledger that cannot be read, a failed release) returns false
// and the caller blocks the operation as it always did, with the lease kept until it expires. The release is
// fenced with this lease and conditioned on BUSY: a lease that is not ours is never touched.
func (x *executor) yieldOnInterrupt(err error) (res *Result, yielded bool, out error) {
	if !x.cleanInterrupt(err) {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(x.ctx), blockTimeout)
	defer cancel()
	op, oerr := x.r.d.Store.GetOp(ctx, x.s.PK, x.opID)
	if oerr != nil || op.Status != model.OpRunning || op.Direction != model.DirectionForward {
		return nil, false, nil
	}
	rows, lerr := x.r.d.Store.ListSteps(ctx, x.s.PK, x.opID)
	if lerr != nil {
		return nil, false, nil
	}
	for _, r := range rows {
		if r.Status == model.StepIntent || r.Status == model.StepUnknown {
			return nil, false, nil
		}
	}
	if x.s.renewer != nil {
		x.s.renewer.Stop() // no renewal may land after the release
	}
	if yerr := x.s.Lease.Yield(ctx); yerr != nil {
		return nil, false, nil
	}
	return x.result(), true, fmt.Errorf("run: interrupted between steps, operation %s is still RUNNING and the reservation was released: %w", x.opID, context.Canceled)
}

func (x *executor) cleanInterrupt(err error) bool {
	if x.ctx.Err() == nil || context.Cause(x.ctx) != context.Canceled || !errors.Is(err, context.Canceled) {
		return false
	}
	var (
		unknown *engine.UnknownError
		failed  *engine.StepFailedError
		write   *engine.WriteError
		restore *RestoreError
	)
	if errors.As(err, &unknown) || errors.As(err, &failed) || errors.As(err, &write) || errors.As(err, &restore) ||
		errors.Is(err, engine.ErrResultUnknown) || errors.Is(err, store.ErrLeaseLost) || errors.Is(err, ErrRenewalFailed) {
		return false
	}
	return len(x.kit.Engine.Open()) == 0
}
