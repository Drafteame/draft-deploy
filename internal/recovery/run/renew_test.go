package run

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// fakeLease is a lease whose renewal the test controls. Time is virtual.
type fakeLease struct {
	clk     *vclock
	mu      sync.Mutex
	expires int64
	err     error
	renewed int
}

func (l *fakeLease) Renew(context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return l.err
	}
	l.renewed++
	l.expires = l.clk.Now().Add(store.LeaseDuration).UnixMilli()
	return nil
}

func (l *fakeLease) ExpiresAt() int64 { l.mu.Lock(); defer l.mu.Unlock(); return l.expires }

func (l *fakeLease) setErr(err error) { l.mu.Lock(); l.err = err; l.mu.Unlock() }

func TestRenewalFailureCancelsWorkBeforeExpiry(t *testing.T) {
	clk := newVClock()
	lease := &fakeLease{clk: clk, expires: clk.Now().Add(store.LeaseDuration).UnixMilli()}
	lease.setErr(errors.New("throttled")) // transient: never renews
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	r := startRenewer(work, lease, clk, cancel)
	defer r.Stop()
	select {
	case <-work.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the work was never canceled")
	}
	r.Stop()
	if cause := context.Cause(work); !errors.Is(cause, ErrRenewalFailed) {
		t.Fatalf("cause = %v", cause)
	}
	left := time.Duration(lease.ExpiresAt()-clk.Now().UnixMilli()) * time.Millisecond
	if left <= store.StopWritingUnder {
		t.Fatalf("canceled with %s left: Guard would already have refused (<= %s)", left, store.StopWritingUnder)
	}
	if left > CancelWhenLeft {
		t.Fatalf("canceled too early: %s left", left)
	}
}

func TestRenewalLostLeaseCancelsAtOnce(t *testing.T) {
	clk := newVClock()
	lease := &fakeLease{clk: clk, expires: clk.Now().Add(store.LeaseDuration).UnixMilli()}
	lease.setErr(fmt.Errorf("renew: %w", store.ErrLeaseLost))
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	r := startRenewer(work, lease, clk, cancel)
	defer r.Stop()
	<-work.Done()
	cause := context.Cause(work)
	if !errors.Is(cause, store.ErrLeaseLost) || !errors.Is(cause, ErrRenewalFailed) {
		t.Fatalf("cause = %v", cause)
	}
	if left := time.Duration(lease.ExpiresAt()-clk.Now().UnixMilli()) * time.Millisecond; left < 4*time.Minute {
		t.Fatalf("a lost lease must cancel on the first tick, %s left", left)
	}
}

func TestRenewalKeepsLeaseAliveAndRecoversFromTransientError(t *testing.T) {
	clk := newVClock()
	lease := &fakeLease{clk: clk, expires: clk.Now().Add(store.LeaseDuration).UnixMilli()}
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	r := startRenewer(work, lease, clk, cancel)
	deadline := time.After(10 * time.Second)
	for {
		lease.mu.Lock()
		n := lease.renewed
		lease.mu.Unlock()
		if n >= 10 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("renewals did not happen")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	r.Stop()
	if work.Err() != nil {
		t.Fatalf("work canceled while renewing: %v", context.Cause(work))
	}
}

// TestRunRenewsWithTheRealLease goes through Run: a store whose writes start to
// fail makes the session's context end before the lease expires.
func TestRunCancelsWorkWhenTheLeaseCannotBeRenewed(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRun(t, e, e.input(h, "x1"))
	e.flaky.setFail(errors.New("dynamodb: throttled"))
	// The renewer follows the virtual clock: the test moves it a second at a time until the margin is reached.
	for i := 0; s.Ctx.Err() == nil; i++ {
		if i >= int(store.LeaseDuration/time.Second) {
			t.Fatal("the work context was never canceled")
		}
		e.clk.Advance(time.Second)
	}
	if !errors.Is(context.Cause(s.Ctx), ErrRenewalFailed) {
		t.Fatalf("cause = %v", context.Cause(s.Ctx))
	}
	if err := s.Lease.Guard(); err != nil {
		t.Fatalf("the lease must still be valid when the work is canceled: %v", err)
	}
	left := time.Duration(s.Lease.ExpiresAt()-e.clk.Now().UnixMilli()) * time.Millisecond
	if left <= store.StopWritingUnder {
		t.Fatalf("%s left", left)
	}
	_ = model.OpPending
}

// slowLease hangs in Renew until its context ends, like a DynamoDB call that
// does not answer. It records how long the attempt was allowed to last.
type slowLease struct {
	fakeLease
	allowed chan time.Duration
}

func (l *slowLease) Renew(ctx context.Context) error {
	if d, ok := ctx.Deadline(); ok {
		l.allowed <- time.Until(d)
	}
	<-ctx.Done()
	return ctx.Err()
}

// TestSlowFailingRenewalIsBoundedByTheMargin: a renewal that hangs and fails must
// not carry the work past CancelWhenLeft: its timeout is what is left above the
// margin, and the work is canceled right after.
func TestSlowFailingRenewalIsBoundedByTheMargin(t *testing.T) {
	clk := newVClock()
	// Only 150 ms (real) above the margin are left when the first renewal starts.
	l := &slowLease{fakeLease: fakeLease{clk: clk, expires: clk.Now().Add(CancelWhenLeft + 150*time.Millisecond).UnixMilli()}, allowed: make(chan time.Duration, 8)}
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	r := startRenewerEvery(work, l, clk, cancel, time.Millisecond, RetryRenewEvery)
	defer r.Stop()
	select {
	case <-work.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the work was never canceled")
	}
	if !errors.Is(context.Cause(work), ErrRenewalFailed) {
		t.Fatalf("cause = %v", context.Cause(work))
	}
	d := <-l.allowed
	if d > 150*time.Millisecond {
		t.Fatalf("the attempt was allowed %s: more than what is left above the margin", d)
	}
	if left := time.Duration(l.ExpiresAt()-clk.Now().UnixMilli()) * time.Millisecond; left > CancelWhenLeft || left <= store.StopWritingUnder {
		t.Fatalf("canceled with %s left, want (%s, %s]", left, store.StopWritingUnder, CancelWhenLeft)
	}
}

func TestFinishStopsTheRenewer(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.deps(), e.input(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	done := s.renewer.done
	select {
	case <-done:
		t.Fatal("the renewer ended before Finish")
	default:
	}
	s.Finish(nil)
	select {
	case <-done:
	default:
		t.Fatal("Finish returned but the renewal goroutine is still running")
	}
	s.Finish(nil) // idempotent
}
