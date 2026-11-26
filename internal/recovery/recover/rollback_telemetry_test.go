package recover

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func TestRollbackTelemetryClosedRollback(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	f := blockedDeploy(t)
	in := f.input("exec-2")
	if _, err := Rollback(ctx, f.deps(), in); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.command", "rollback")
	run.RequireAttr(t, "deploy.service", "svc")
	run.RequireAttr(t, "deploy.stage", "dev")
	run.RequireAttr(t, "deploy.op.id", rbOp)
	run.RequireAttr(t, "deploy.op.direction", "ROLLBACK")
	run.RequireAttr(t, "deploy.outcome", "rolled_back")
	run.RequireAttr(t, "deploy.generation.closed", int64(2))
	if run.StatusCode != 0 {
		t.Fatalf("recovery.run status %v on a rollback that closed", run.StatusCode)
	}
	steps := rec.Named(telemetry.SpanStep)
	if len(steps) < 4 { // 2 restores, 2 validations
		t.Fatalf("step spans = %d, want one per restore and validation", len(steps))
	}
	for _, s := range steps {
		if s.ParentID != run.SpanID {
			t.Fatalf("step span %s is not a child of recovery.run:\n%s", s.Name, rec.Tree())
		}
	}
	telemetrytest.AssertNoValue(t, rec, rbSecret, in.Owner.Name)
}

func TestRollbackTelemetryBlocked(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	f := blockedDeploy(t)
	f.lst.failList = true // the code was applied: the mappings must be read, and they cannot
	if _, err := Rollback(ctx, f.deps(), f.input("exec-2")); !errors.Is(err, ErrRollbackBlocked) {
		t.Fatalf("err = %v", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.outcome", "blocked")
	run.RequireAttr(t, "deploy.block.reason", "MANUAL_INTERVENTION")
	if len(run.EventsNamed(telemetry.EventBlocked)) != 1 {
		t.Fatalf("events = %+v, want exactly one `blocked`", run.Events)
	}
	telemetrytest.AssertNoValue(t, rec, rbSecret)
}

func TestRollbackTelemetryBusyAndRefusals(t *testing.T) {
	t.Run("busy", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := blockedDeploy(t)
		f.gh.SetRun(rbRepo, 4821, 1, awsapi.RunInProgress)
		f.gh.SetCancelCompletes(false)
		if _, err := Rollback(ctx, f.deps(), f.input("exec-2")); !errors.Is(err, ErrRollbackBusy) {
			t.Fatalf("err = %v", err)
		}
		run := rec.One(t, telemetry.SpanRun)
		run.RequireAttr(t, "deploy.outcome", "busy")
		run.RequireError(t, telemetry.ClassConflict)
	})
	t.Run("an op that already ended", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newRBFx(t, "a")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
		if err := f.old.Transact(t.Context(), store.UpdateRow(model.Key{PK: rbPK, SK: model.OpSK(rbOp)}, 1, []store.Change{store.Set("status", model.OpFailed)})); err != nil {
			t.Fatal(err)
		}
		if _, err := Rollback(ctx, f.deps(), f.input("exec-2")); !errors.Is(err, ErrRollbackFinal) {
			t.Fatalf("err = %v", err)
		}
		run := rec.One(t, telemetry.SpanRun)
		run.RequireError(t, telemetry.ClassConflict)
		run.RequireAttr(t, "deploy.outcome", "failed")
	})
	t.Run("no open operation", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newRBFx(t, "a")
		if _, err := Rollback(ctx, f.deps(), f.input("exec-2")); !errors.Is(err, ErrNothingToRollback) {
			t.Fatalf("err = %v", err)
		}
		rec.One(t, telemetry.SpanRun).RequireError(t, telemetry.ClassNotFound)
	})
	t.Run("bad input", func(t *testing.T) {
		rec, ctx := telemetrytest.NewRecorder(t)
		f := newRBFx(t, "a")
		in := f.input("exec-2")
		in.Service = ""
		if _, err := Rollback(ctx, f.deps(), in); !errors.Is(err, ErrRollbackInput) {
			t.Fatalf("err = %v", err)
		}
		if n := len(rec.Spans()); n != 0 {
			t.Fatalf("an invalid request opens no span, got %d", n)
		}
	})
}

func TestRollbackErrorClasses(t *testing.T) {
	for _, tc := range []struct {
		err   error
		class string
	}{
		{ErrRollbackInput, telemetry.ClassValidation},
		{ErrNothingToRollback, telemetry.ClassNotFound},
		{&FinalOpError{Status: model.OpFailed}, telemetry.ClassConflict},
		{&IrreversibleError{}, telemetry.ClassConflict},
		{ErrRollbackPending, telemetry.ClassConflict},
		{ErrRollbackNotDeploy, telemetry.ClassConflict},
		{ErrRollbackBusy, telemetry.ClassConflict},
	} {
		if got := telemetry.ClassifyError(tc.err); got != tc.class {
			t.Errorf("class of %v = %q, want %q", tc.err, got, tc.class)
		}
	}
}
