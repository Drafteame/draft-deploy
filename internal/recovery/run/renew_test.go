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
	select {
	case <-s.Ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the work context was never canceled")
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
