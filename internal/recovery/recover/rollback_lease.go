package recover

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// ErrRollbackLease: the lease of the rollback could not be kept, so the work was
// cancelled before it could expire. The block reason is LEASE_LOST.
var ErrRollbackLease = errors.New("recover: the lease could not be renewed")

// Renewal timing, the same margins as G1's renewer: the work is cancelled when a
// renewal fails and this much or less is left, above store.StopWritingUnder so
// the reads that carry no Guard (GetAlias, GetFunction) stop before the lease can
// expire.
const (
	renewCancelWhenLeft = store.StopWritingUnder + 10*time.Second
	renewRetryEvery     = 5 * time.Second
	renewTimeout        = 20 * time.Second
)

// renewal renews the lease in its own goroutine and cancels the work context,
// with a cause, when it cannot.
type renewal struct {
	stop context.CancelFunc
	done chan struct{}
	once sync.Once
}

// startRenewal starts the goroutine; Stop must be called. now is the store clock.
func startRenewal(work context.Context, l *store.Lease, sleep func(context.Context, time.Duration) error, now func() int64, cancel context.CancelCauseFunc, every, retry time.Duration) *renewal {
	ctx, stop := context.WithCancel(work)
	r := &renewal{stop: stop, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		wait := every
		var last error
		for {
			if last != nil {
				wait = min(retry, max(time.Duration(l.ExpiresAt()-now())*time.Millisecond-renewCancelWhenLeft, 0))
			}
			if sleep(ctx, wait) != nil {
				return
			}
			left := time.Duration(l.ExpiresAt()-now()) * time.Millisecond
			if left <= renewCancelWhenLeft {
				cancel(fmt.Errorf("%w: %s left: %w", ErrRollbackLease, max(left, 0), errors.Join(last, store.ErrLeaseTooShort)))
				return
			}
			rctx, done := context.WithTimeout(ctx, min(renewTimeout, left-renewCancelWhenLeft))
			err := l.Renew(rctx)
			done()
			if ctx.Err() != nil {
				return
			}
			switch {
			case err == nil:
				last, wait = nil, every
			case errors.Is(err, store.ErrLeaseLost):
				cancel(fmt.Errorf("%w: %w", ErrRollbackLease, err))
				return
			default:
				last = err
			}
		}
	}()
	return r
}

// Stop ends the goroutine and waits for it. It is idempotent.
func (r *renewal) Stop() {
	r.once.Do(func() {
		r.stop()
		<-r.done
	})
}
