package recover

import (
	"errors"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// A successful adoption of a BLOCKED service: recovery.run (command adopt) >
// recovery.adopt > recovery.baseline.put and recovery.close, the common attributes
// of the operation, closed outcome, and not a single secret in any span.
func TestAdoptTelemetrySuccess(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := newAdoptFixture(t, true)
	if _, err := RunAdopt(ctx, f.runDeps(), f.request()); err != nil {
		t.Fatal(err)
	}
	run := rec.One(t, telemetry.SpanRun)
	adopt := rec.One(t, telemetry.SpanAdopt)
	put := rec.One(t, telemetry.SpanBaselinePut)
	closeSpan := rec.One(t, telemetry.SpanClose)
	if adopt.ParentID != run.SpanID || put.ParentID != adopt.SpanID || closeSpan.ParentID != adopt.SpanID {
		t.Fatalf("tree:\n%s", rec.Tree())
	}
	run.RequireAttr(t, "deploy.command", "adopt")
	run.RequireAttr(t, "deploy.service", adoptSvc)
	run.RequireAttr(t, "deploy.stage", adoptStage)
	run.RequireAttr(t, "deploy.op.id", testOpID)
	run.RequireAttr(t, "deploy.outcome", "closed")
	run.RequireAttr(t, "deploy.generation.closed", int64(adoptBaseGen+1))
	run.RequireAttr(t, "deploy.lease.epoch", int64(2))
	adopt.RequireAttr(t, "deploy.op.kind", "DEPLOY")
	adopt.RequireAttr(t, "deploy.generation.base", int64(adoptBaseGen))
	closeSpan.RequireAttr(t, "db.transaction.items", int64(3))
	closeSpan.RequireAttr(t, "db.condition_failed", false)
	closeSpan.RequireAttr(t, "db.own_write", false)
	put.RequireAttr(t, "baseline.sha256", f.state().BaselineSHA256)
	telemetrytest.AssertNoValue(t, rec, adoptSecret, adoptWhy, adoptActorS)
}

// A refusal ends the adopt span with its error class and the run as failed; busy
// ends it as busy; a missing reason is a validation error. No spans are left open
// (the recorder fails the test otherwise) and no secret is recorded.
func TestAdoptTelemetryErrorPaths(t *testing.T) {
	t.Parallel()
	t.Run("not adoptable is a conflict", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newAdoptFixture(t, false)
		r := f.request()
		r.OpID = "op-nope"
		if _, err := RunAdopt(ctx, f.runDeps(), r); !errors.Is(err, ErrNotAdoptable) {
			t.Fatalf("err=%v", err)
		}
		run := rec.One(t, telemetry.SpanRun)
		run.RequireError(t, telemetry.ClassConflict)
		run.RequireAttr(t, "deploy.outcome", "failed")
		telemetrytest.AssertNoValue(t, rec, adoptSecret, adoptWhy, adoptActorS)
	})
	t.Run("no reason is a validation error", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newAdoptFixture(t, true)
		l := f.takeLease("exec-2")
		in := f.input(l)
		in.Reason = ""
		if _, err := Adopt(ctx, f.deps, in); !errors.Is(err, ErrAdoptInput) {
			t.Fatalf("err=%v", err)
		}
		rec.One(t, telemetry.SpanAdopt).RequireError(t, telemetry.ClassValidation)
		telemetrytest.AssertNoValue(t, rec, adoptSecret, adoptActorS)
	})
	t.Run("a lease that is not ours is a conflict", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newAdoptFixture(t, true)
		l := f.takeLease("exec-2")
		if err := l.Release(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := Adopt(ctx, f.deps, f.input(l)); !errors.Is(err, ErrAdoptLease) {
			t.Fatalf("err=%v", err)
		}
		rec.One(t, telemetry.SpanAdopt).RequireError(t, telemetry.ClassConflict)
	})
	t.Run("a race on the close is conditional_failed", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newAdoptFixture(t, true)
		l := f.takeLease("exec-2")
		d := f.deps
		d.Store = &hookTx{AdoptStore: f.st, hook: func() {
			op := f.op(testOpID)
			_ = f.st.Do(t.Context(), updatePhase(op))
		}}
		if _, err := Adopt(ctx, d, f.input(l)); !errors.Is(err, ErrAdoptConflict) {
			t.Fatalf("err=%v", err)
		}
		adopt := rec.One(t, telemetry.SpanAdopt)
		adopt.RequireError(t, telemetry.ClassConditionalFailed)
		rec.One(t, telemetry.SpanClose).RequireAttr(t, "db.condition_failed", true)
		telemetrytest.AssertNoValue(t, rec, adoptSecret, adoptWhy)
	})
	t.Run("a lost answer is an own write", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newAdoptFixture(t, true)
		d := f.deps
		d.Store = &lostAnswer{AdoptStore: f.st}
		if _, err := Adopt(ctx, d, f.input(f.takeLease("exec-2"))); err != nil {
			t.Fatal(err)
		}
		c := rec.One(t, telemetry.SpanClose)
		c.RequireAttr(t, "db.own_write", true)
		c.RequireAttr(t, "db.condition_failed", true) // DBInfo rule: own_write implies condition_failed
	})
	t.Run("busy ends the run as busy", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newAdoptFixture(t, true)
		f.clock.t = time.UnixMilli(1_700_000_000_000).Add(time.Second)
		if _, err := RunAdopt(ctx, f.runDeps(), f.request()); err == nil {
			t.Fatal("want a refusal")
		}
		rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.outcome", "busy")
	})
	t.Run("a service held by a running deploy ends the run as busy", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newAdoptFixture(t, false)
		l, err := f.st.Acquire(t.Context(), testPK, f.owner("exec-5"), adoptBaseGen, testOpID)
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Transact(t.Context(), store.Create(model.Op{Key: model.Key{PK: testPK, SK: model.OpSK(testOpID)}, Kind: model.OpKindDeploy,
			Status: model.OpRunning, Direction: model.DirectionForward, Revision: 1, BaseGeneration: adoptBaseGen})); err != nil {
			t.Fatal(err)
		}
		if _, err := RunAdopt(ctx, f.runDeps(), f.request()); !errors.Is(err, ErrAdoptBusy) {
			t.Fatalf("err=%v", err)
		}
		run := rec.One(t, telemetry.SpanRun)
		run.RequireAttr(t, "deploy.outcome", "busy")
		run.RequireError(t, telemetry.ClassConflict)
	})
	t.Run("a free adoption records the lease acquire", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newAdoptFixture(t, false)
		if _, err := RunAdopt(ctx, f.runDeps(), f.request()); err != nil {
			t.Fatal(err)
		}
		acq := rec.One(t, telemetry.SpanLeaseAcquire)
		acq.RequireAttr(t, "lease.outcome", "acquired")
		acq.RequireAttr(t, "db.transaction.items", int64(2))
		run := rec.One(t, telemetry.SpanRun)
		run.RequireAttr(t, "deploy.op.kind", "ADOPT")
		if acq.ParentID != run.SpanID {
			t.Fatalf("tree:\n%s", rec.Tree())
		}
	})
}

func updatePhase(op model.Op) store.Write {
	return store.UpdateRow(model.Key{PK: testPK, SK: op.SK}, op.Revision, []store.Change{store.Set("phase", model.PhaseReconciling)})
}
