package recover

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const (
	cancelSecretReason    = "SECRETREASON"
	cancelFirstTraceID    = "4bf92f3577b34da6a3ce929d0e0e4736"
	cancelFirstTraceParen = "00-" + cancelFirstTraceID + "-00f067aa0ba902b7-01"
)

func TestCancelTelemetrySuccess(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	op, err := e.st.GetOp(ctx, pk, "op1")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Do(ctx, store.UpdateRow(model.Key{PK: pk, SK: model.OpSK("op1")}, op.Revision,
		[]store.Change{store.Set("traceParent", cancelFirstTraceParen)})); err != nil {
		t.Fatal(err)
	}
	c, _ := cancelOver(e)
	req := cancelReq(cancelSecretReason)

	if _, err := c.Cancel(ctx, req); err != nil {
		t.Fatal(err)
	}
	run := rec.One(t, telemetry.SpanRun)
	cancel := rec.One(t, telemetry.SpanCancel)
	if cancel.ParentID != run.SpanID || len(rec.Children(run)) != 1 {
		t.Fatalf("tree must be recovery.run > recovery.cancel:\n%s", rec.Tree())
	}
	run.RequireAttr(t, "deploy.command", "cancel")
	run.RequireAttr(t, "deploy.service", "orders")
	run.RequireAttr(t, "deploy.stage", "prod")
	run.RequireAttr(t, "deploy.op.id", "op1")
	run.RequireAttr(t, "deploy.lease.epoch", int64(5))
	run.RequireAttr(t, "deploy.resumed", true)
	run.RequireNoAttr(t, "deploy.outcome")
	if len(run.Links) != 1 || run.Links[0].SpanContext.TraceID().String() != cancelFirstTraceID {
		t.Fatalf("links %+v", run.Links)
	}
	cancel.RequireAttr(t, "lease.outcome", "acquired")
	cancel.RequireAttr(t, "db.transaction.items", int64(2))
	cancel.RequireAttr(t, "db.condition_failed", false)
	if cancel.StatusCode != 0 {
		t.Fatalf("status %v", cancel.StatusCode)
	}
	telemetrytest.AssertNoValue(t, rec, cancelSecretReason, req.Owner)
}

func TestCancelTelemetryBusy(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, model.AvailabilityBusy, "op1")
	st.LeaseOwner, st.LeaseEpoch, st.LeaseRunID = "run-live", 4, "77/2"
	st.LeaseExpiresAt = statusTestNow.UnixMilli() + 60_000
	e.put(st, statusTestOp(pk, "op1", model.OpRunning))
	c, _ := cancelOver(e)

	if _, err := c.Cancel(ctx, cancelReq(cancelSecretReason)); !errors.Is(err, ErrCancelBusy) {
		t.Fatalf("err=%v", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.outcome", "busy")
	run.RequireAttr(t, "deploy.op.id", "op1")
	cancel := rec.One(t, telemetry.SpanCancel)
	cancel.RequireError(t, telemetry.ClassConflict)
	cancel.RequireAttr(t, "lease.outcome", "busy")
	cancel.RequireAttr(t, "lease.holder.run_id", "77/2")
	// Decision: the busy message names the holder (opaque owner and run id),
	// so it is also the error.message of the span. The reason never appears.
	if msg := cancel.String("error.message"); !strings.Contains(msg, "77/2") || !strings.Contains(msg, "run-live") {
		t.Fatalf("error.message %q", msg)
	}
	telemetrytest.AssertNoValue(t, rec, cancelSecretReason)
}

func TestCancelTelemetryRejectedBecauseAWSWasTouched(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	cancelSetup(e, statusTestStep(pk, "op1", 1, model.StepUpdateCode, model.StepIntent))
	c, _ := cancelOver(e)

	if _, err := c.Cancel(ctx, cancelReq(cancelSecretReason)); !errors.Is(err, ErrCannotCancel) {
		t.Fatalf("err=%v", err)
	}
	rec.One(t, telemetry.SpanCancel).RequireError(t, telemetry.ClassConflict)
	run := rec.One(t, telemetry.SpanRun)
	run.RequireError(t, telemetry.ClassConflict)
	run.RequireAttr(t, "deploy.outcome", "failed")
	telemetrytest.AssertNoValue(t, rec, cancelSecretReason)
}

func TestCancelTelemetryLeaseErrorIsNotBusy(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newStatusEnv(t)
	cancelSetup(e)
	boom := errors.New("lease backend exploded")
	if _, err := NewCanceller(e.st, failingLease{boom}).Cancel(ctx, cancelReq(cancelSecretReason)); !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
	cancel := rec.One(t, telemetry.SpanCancel)
	cancel.RequireError(t, telemetry.ClassUnknown)
	rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.outcome", "failed")
	cancel.RequireNoAttr(t, "lease.outcome")
}

func TestCancelTelemetryConflictWrapsTransactionCanceled(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	c := NewCanceller(racingStore{cancelStore: e.st, beforeTransact: func() {
		op, _ := e.st.GetOp(ctx, pk, "op1")
		if err := e.st.Do(ctx, store.UpdateRow(model.Key{PK: pk, SK: model.OpSK("op1")}, op.Revision,
			[]store.Change{store.Set("phase", model.PhaseObserving)})); err != nil {
			t.Error(err)
		}
	}}, &statusTestLease{st: e.st})

	_, err := c.Cancel(ctx, cancelReq(cancelSecretReason))
	if !errors.Is(err, ErrCancelConflict) || !errors.Is(err, store.ErrTransactionCanceled) {
		t.Fatalf("err=%v", err)
	}
	cancel := rec.One(t, telemetry.SpanCancel)
	cancel.RequireError(t, telemetry.ClassConditionalFailed)
	cancel.RequireAttr(t, "db.condition_failed", true)
	cancel.RequireAttr(t, "db.transaction.items", int64(2))
}

func TestCancelTelemetryInvalidInputIsValidationAndReadsNothing(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newStatusEnv(t)
	cancelSetup(e)
	rr := &statusReadRecorder{DynamoDB: e.ddb}
	c := NewCanceller(newStatusStoreOver(t, rr), &statusTestLease{st: e.st})

	if _, err := c.Cancel(ctx, cancelReq("")); !errors.Is(err, ErrCancelInput) {
		t.Fatalf("err=%v", err)
	}
	if rr.reads != 0 {
		t.Fatalf("an invalid request must not read DynamoDB, got %d reads", rr.reads)
	}
	rec.One(t, telemetry.SpanCancel).RequireError(t, telemetry.ClassValidation)
	rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.outcome", "failed")
}

func TestCancelTelemetryNothingToCancelIsNotFound(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newStatusEnv(t)
	c, _ := cancelOver(e) // no service recorded at all

	if _, err := c.Cancel(ctx, cancelReq(cancelSecretReason)); !errors.Is(err, ErrNothingToCancel) {
		t.Fatalf("err=%v", err)
	}
	rec.One(t, telemetry.SpanCancel).RequireError(t, telemetry.ClassNotFound)
}
