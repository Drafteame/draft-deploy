package store

import (
	"errors"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func acquireSpan(t *testing.T, rec *telemetrytest.Recorder) telemetrytest.Span {
	t.Helper()
	return rec.One(t, telemetry.SpanLeaseAcquire)
}

func TestAcquireSpanOK(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	if _, err := s.Acquire(ctx, testPK, ownerN(t, 1), 12, "op-A"); err != nil {
		t.Fatal(err)
	}
	sp := acquireSpan(t, rec)
	sp.RequireAttr(t, "lease.outcome", "acquired")
	sp.RequireAttr(t, "deploy.lease.epoch", int64(4))
	sp.RequireNoAttr(t, "lease.holder.run_id")
	if sp.StatusCode == codes.Error {
		t.Fatal("a successful acquire marked the span failed")
	}
}

// TestAcquireSpanAgainstALiveLease: another run holds a live lease: outcome
// busy, the holder's run id, and a conditional_failed error.
func TestAcquireSpanAgainstALiveLease(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	first := ownerN(t, 1)
	mustAcquire(t, s, first, 12, "op-A")
	if _, err := s.Acquire(ctx, testPK, ownerN(t, 2), 12, "op-B"); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err = %v", err)
	}
	sp := acquireSpan(t, rec)
	sp.RequireAttr(t, "lease.outcome", "busy")
	sp.RequireAttr(t, "lease.holder.run_id", first.RunID)
	sp.RequireError(t, telemetry.ClassConditionalFailed)
}

func TestAcquireSpanStaleTakeoverRequired(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	first := ownerN(t, 1)
	mustAcquire(t, s, first, 12, "op-A")
	clock.Advance(LeaseDuration + time.Second)
	if _, err := s.Acquire(ctx, testPK, ownerN(t, 2), 12, "op-B"); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err = %v", err)
	}
	sp := acquireSpan(t, rec)
	sp.RequireAttr(t, "lease.outcome", "stale_takeover_required")
	sp.RequireAttr(t, "lease.holder.run_id", first.RunID)
	sp.RequireError(t, telemetry.ClassConditionalFailed)
}

// A stale generation is not a busy service: no outcome, only the error.
func TestAcquireSpanStaleGenerationHasNoOutcome(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 13, 3)
	if _, err := s.Acquire(ctx, testPK, ownerN(t, 1), 12, "op-A"); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err = %v", err)
	}
	sp := acquireSpan(t, rec)
	sp.RequireNoAttr(t, "lease.outcome")
	sp.RequireError(t, telemetry.ClassConditionalFailed)
}

func TestRenewSpanOK(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	clock.Advance(RenewEvery)
	if err := l.Renew(ctx); err != nil {
		t.Fatal(err)
	}
	sp := rec.One(t, telemetry.SpanLeaseRenew)
	sp.RequireAttr(t, "lease.outcome", "renewed")
	sp.RequireAttr(t, "lease.remaining_ms", (LeaseDuration - RenewEvery).Milliseconds()) // left when it started
	sp.RequireAttr(t, "deploy.lease.epoch", int64(4))
	if len(sp.Events) != 0 || sp.StatusCode == codes.Error {
		t.Fatalf("a good renewal has no events and no error: %+v", sp)
	}
}

// TestRenewSpanLost: a takeover got in first; the renewal fails with the
// events lease.renew_failed and lease.lost.
func TestRenewSpanLost(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	old := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	expireAndTakeOver(t, s, clock, ownerN(t, 2))
	if err := old.Renew(ctx); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("err = %v", err)
	}
	sp := rec.One(t, telemetry.SpanLeaseRenew)
	sp.RequireError(t, telemetry.ClassConditionalFailed)
	sp.RequireAttr(t, "lease.outcome", "lost")
	sp.RequireNoAttr(t, "lease.remaining_ms") // already expired when it tried: nothing left to report
	failed := sp.EventsNamed(telemetry.EventLeaseRenewFailed)
	if len(failed) != 1 || failed[0].Attrs["error.class"].AsString() != telemetry.ClassConditionalFailed {
		t.Fatalf("renew_failed events = %+v", failed)
	}
	lost := sp.EventsNamed(telemetry.EventLeaseLost)
	if len(lost) != 1 || lost[0].Attrs["deploy.lease.epoch"].AsInt64() != old.Epoch {
		t.Fatalf("lost events = %+v", lost)
	}
}

// TestRenewSpanTransientError: a transient failure emits renew_failed with its
// class but never lease.lost, and no outcome.
func TestRenewSpanTransientError(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, db := newCountStore(t)
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	db.set(true)
	if err := l.Renew(ctx); err == nil {
		t.Fatal("want an error")
	}
	sp := rec.One(t, telemetry.SpanLeaseRenew)
	sp.RequireError(t, telemetry.ClassTimeout)
	sp.RequireNoAttr(t, "lease.outcome")
	if ev := sp.EventsNamed(telemetry.EventLeaseRenewFailed); len(ev) != 1 || ev[0].Attrs["error.class"].AsString() != telemetry.ClassTimeout {
		t.Fatalf("renew_failed events = %+v", ev)
	}
	if len(sp.EventsNamed(telemetry.EventLeaseLost)) != 0 {
		t.Fatal("a transient error is not a lost lease")
	}
}

// Release opens no span of its own (its callers own them) and does not disturb
// the span in the context.
func TestReleaseOpensNoSpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	if err := l.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rec.Named(telemetry.SpanLeaseAcquire); len(got) != 0 {
		t.Fatalf("spans = %+v", got)
	}
	if got := rec.Named(telemetry.SpanLeaseRenew); len(got) != 0 {
		t.Fatalf("spans = %+v", got)
	}
}

// TestLeaseTelemetryNeverCarriesTheOwner: the execution id inside the owner
// name must not reach any span, event or error message.
func TestLeaseTelemetryNeverCarriesTheOwner(t *testing.T) {
	t.Parallel()
	const secret = "SENTINEL-EXEC-ID-7f3a9c1e5b2d4086"
	rec, ctx := telemetrytest.NewRecorder(t)
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	o, err := NewOwner(4801, 1, secret)
	if err != nil {
		t.Fatal(err)
	}
	var l *Lease
	if l, err = s.Acquire(ctx, testPK, o, 12, "op-A"); err != nil {
		t.Fatal(err)
	}
	if err := l.Renew(ctx); err != nil {
		t.Fatal(err)
	}
	// Busy for another, and lost after a takeover.
	if _, err := s.Acquire(ctx, testPK, ownerN(t, 2), 12, "op-B"); err == nil {
		t.Fatal("want busy")
	}
	expireAndTakeOver(t, s, clock, ownerN(t, 3))
	if err := l.Renew(ctx); !errors.Is(err, ErrLeaseLost) {
		t.Fatal(err)
	}
	if len(rec.Spans()) < 4 {
		t.Fatalf("spans = %d, want the acquire and renew spans", len(rec.Spans()))
	}
	telemetrytest.AssertNoValue(t, rec, secret)
}
