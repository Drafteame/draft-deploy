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
// cannot (the lease was lost, or renewals keep failing) it cancels the work
// context with a cause, so the work stops BEFORE the lease expires.
//
// The decision is taken BEFORE each attempt, with the time left at that moment:
// if CancelWhenLeft or less is left the work is canceled without trying again,
// and an attempt gets a timeout of at most (left - CancelWhenLeft), so a renewal
// that hangs cannot carry the work past the margin. The clock is injectable:
// Sleep waits, Now says how much is left.
type renewer struct {
	lease  renewable
	clock  engine.Clock
	cancel context.CancelCauseFunc
	stop   context.CancelFunc
	done   chan struct{}
	once   sync.Once
	// every and retry are the cadences (the constants; tests shorten them).
	every, retry time.Duration
}

// startRenewer starts the goroutine. work is the context to cancel; the returned
// renewer must be stopped with Stop.
func startRenewer(work context.Context, lease renewable, clk engine.Clock, cancel context.CancelCauseFunc) *renewer {
	return startRenewerEvery(work, lease, clk, cancel, store.RenewEvery, RetryRenewEvery)
}

func startRenewerEvery(work context.Context, lease renewable, clk engine.Clock, cancel context.CancelCauseFunc, every, retry time.Duration) *renewer {
	ctx, stop := context.WithCancel(work)
	r := &renewer{lease: lease, clock: clk, cancel: cancel, stop: stop, done: make(chan struct{}), every: every, retry: retry}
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

func (r *renewer) left() time.Duration {
	return time.Duration(r.lease.ExpiresAt()-r.clock.Now().UnixMilli()) * time.Millisecond
}

func (r *renewer) loop(ctx context.Context) {
	defer close(r.done)
	wait := r.every
	var last error
	for {
		if last != nil {
			// After a failure wake up no later than the margin.
			wait = min(r.retry, max(r.left()-CancelWhenLeft, 0))
		}
		if err := r.clock.Sleep(ctx, wait); err != nil {
			return // stopped or the work was canceled
		}
		left := r.left()
		if left <= CancelWhenLeft {
			r.cancel(fmt.Errorf("%w: %s left: %w", ErrRenewalFailed, max(left, 0), errors.Join(last, errNoTime)))
			return
		}
		rctx, cancel := context.WithTimeout(ctx, min(RenewTimeout, left-CancelWhenLeft))
		err := r.lease.Renew(rctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		switch {
		case err == nil:
			last, wait = nil, r.every
		case errors.Is(err, store.ErrLeaseLost):
			r.cancel(fmt.Errorf("%w: %w", ErrRenewalFailed, err))
			return
		default:
			last = err
		}
	}
}

var errNoTime = errors.New("no time left to try again")
