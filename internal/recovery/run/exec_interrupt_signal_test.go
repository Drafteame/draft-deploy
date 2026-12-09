package run

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// sigint delivers a real SIGINT to this process while the run is in the hold, with the context that main.go builds
// (signal.NotifyContext). Its cause is NOT context.Canceled: it is "interrupt signal received", which is what the earlier tests,
// that canceled with a plain cancel(), did not model.
func sigintInTheHold(t *testing.T, d *Deps, stop func()) {
	t.Helper()
	sleep := d.Sleep
	sent := false
	d.Sleep = func(c context.Context, dur time.Duration) error {
		if !sent {
			sent = true
			if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
				t.Error(err)
			}
			select {
			case <-c.Done():
			case <-time.After(5 * time.Second):
				t.Error("the signal did not cancel the context")
			}
		}
		return sleep(c, dur)
	}
	_ = stop
}

func TestRealSIGINTInTheHoldIsACleanCut(t *testing.T) {
	for _, n := range []int{1, 2} {
		e, in, _, d := pollService(t, n, "dev", healthy(30*time.Second))
		rec, rctx := telemetrytest.NewRecorder(t)
		ctx, stop := signal.NotifyContext(rctx, os.Interrupt, syscall.SIGTERM)
		sigintInTheHold(t, &d, stop)
		rep, err := Deploy(ctx, d, in)
		stop()
		if cause := context.Cause(ctx); cause == context.Canceled {
			t.Fatalf("the cause of a signal is %v: this test does not model main.go", cause)
		}
		st, gerr := e.store.GetState(t.Context(), rPK)
		if gerr != nil {
			t.Fatal(gerr)
		}
		requireCleanCut(t, e, rep, err, st)
		run := rec.One(t, telemetry.SpanRun)
		if run.StatusCode == codes.Error {
			t.Fatalf("deploy span is Error for a clean interrupt")
		}
		run.RequireAttr(t, "deploy.outcome", "interrupted")
	}
}

// A lease that cannot be renewed also cancels the work context, but its cause is ours: that is not an interruption, the operation
// blocks and the reservation is kept.
func TestCancelBecauseTheLeaseCannotBeRenewedIsNotAnInterruption(t *testing.T) {
	e, in, _, d := pollService(t, 1, "dev", healthy(30*time.Second))
	ctx, cancel := context.WithCancelCause(t.Context())
	sleep := d.Sleep
	d.Sleep = func(c context.Context, dur time.Duration) error {
		cancel(ErrRenewalFailed)
		return sleep(c, dur)
	}
	_, err := Deploy(ctx, d, in)
	st, _ := e.store.GetState(t.Context(), rPK)
	if st.LeaseOwner == "" || st.Availability == "BUSY" {
		t.Fatalf("state = %+v, want the reservation kept (err %v)", st, err)
	}
}
