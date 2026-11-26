package run

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Renewal timing.
const (
	// CancelWhenLeft: when a renewal fails and the lease has this much or less
	// left, the work context is canceled. It is above store.StopWritingUnder
	// (Guard already refuses AWS writes below it) so reads that carry no Guard
	// (CloudWatch, GetFunction, GetAlias) stop before the lease can expire.
	CancelWhenLeft = store.StopWritingUnder + 10*time.Second
	// RetryRenewEvery is the pause before retrying a renewal that failed with a
	// transient error.
	RetryRenewEvery = 5 * time.Second
	// RenewTimeout bounds one renewal call.
	RenewTimeout = 20 * time.Second
)

// renewable is what the renewer needs from *store.Lease.
type renewable interface {
	Renew(ctx context.Context) error
	ExpiresAt() int64
}

// renewer renews the lease every store.RenewEvery in its own goroutine. When it
// cannot (the lease was lost, or renewals keep failing until CancelWhenLeft is
// reached) it cancels the work context with a cause, so the work stops BEFORE the
// lease expires. The clock is injectable: Sleep waits, Now says how much is left.
type renewer struct {
	lease  renewable
	clock  engine.Clock
	cancel context.CancelCauseFunc
	stop   context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// startRenewer starts the goroutine. work is the context to cancel; the returned
// renewer must be stopped with Stop.
func startRenewer(work context.Context, lease renewable, clk engine.Clock, cancel context.CancelCauseFunc) *renewer {
	ctx, stop := context.WithCancel(work)
	r := &renewer{lease: lease, clock: clk, cancel: cancel, stop: stop, done: make(chan struct{})}
	go r.loop(ctx)
	return r
}

// Stop ends the goroutine and waits for it. It is idempotent.
func (r *renewer) Stop() {
	r.once.Do(func() {
		r.stop()
		<-r.done
	})
}

func (r *renewer) loop(ctx context.Context) {
	defer close(r.done)
	wait := store.RenewEvery
	for {
		if err := r.clock.Sleep(ctx, wait); err != nil {
			return // stopped or the work was canceled
		}
		rctx, cancel := context.WithTimeout(ctx, RenewTimeout)
		err := r.lease.Renew(rctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		switch {
		case err == nil:
			wait = store.RenewEvery
		case errors.Is(err, store.ErrLeaseLost):
			r.cancel(fmt.Errorf("%w: %w", ErrRenewalFailed, err))
			return
		default:
			left := time.Duration(r.lease.ExpiresAt()-r.clock.Now().UnixMilli()) * time.Millisecond
			if left <= CancelWhenLeft {
				r.cancel(fmt.Errorf("%w: %s left: %w", ErrRenewalFailed, max(left, 0), err))
				return
			}
			wait = RetryRenewEvery
		}
	}
}
