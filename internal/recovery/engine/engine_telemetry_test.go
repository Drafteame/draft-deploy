package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const secret = "s3cr3t-sentinel-value"

func child(t *testing.T, rec *telemetrytest.Recorder, parent telemetrytest.Span, name telemetry.SpanName) telemetrytest.Span {
	t.Helper()
	for _, c := range rec.Children(parent) {
		if c.Name == name.String() {
			return c
		}
	}
	t.Fatalf("span %q has no child %q", parent.Name, name)
	return telemetrytest.Span{}
}

func TestStepSpanTreeAndMandatoryAttributes(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	rec, ctx := telemetrytest.NewRecorder(t)
	spec := e.spec(256)
	spec.Desired = `{"token":"` + secret + `"}` // goes to the ledger, never to telemetry
	spec.Call = func(c context.Context) (string, error) {
		_, err := e.setMemory(256)(c)
		return "result " + secret, err
	}
	if _, err := e.engine().Run(ctx, spec); err != nil {
		t.Fatal(err)
	}
	step := rec.One(t, telemetry.SpanStep)
	for k, v := range map[string]any{
		"step.seq": 1, "step.kind": "UPDATE_PUBLISHED_CONFIG", "step.function": fnName, "step.status": "CONFIRMED",
		"step.attempts": 1, "step.retry.count": 0, "step.retry.backoff_ms": 0, "step.throttled.count": 0, "step.already_applied": false,
	} {
		step.RequireAttr(t, k, v)
	}
	step.RequireNoAttr(t, "error.class")
	step.RequireNoAttr(t, "step.wait_ms") // only when the step waited
	if step.StatusCode != 0 {
		t.Fatalf("status = %v, want Unset", step.StatusCode)
	}
	if step.ParentID != trace.SpanFromContext(ctx).SpanContext().SpanID().String() {
		t.Fatal("recovery.step must hang from the context's span")
	}
	for _, name := range []telemetry.SpanName{telemetry.SpanStepIntent, telemetry.SpanStepConfirm} {
		c := child(t, rec, step, name)
		c.RequireAttr(t, "db.condition_failed", false)
		c.RequireAttr(t, "db.own_write", false)
		c.RequireAttr(t, "db.transaction.items", 2) // the fence check and the step
	}
	if got := len(rec.Children(step)); got != 2 {
		t.Fatalf("children = %d, want intent and confirm", got)
	}
	telemetrytest.AssertNoValue(t, rec, secret)
}

func TestStepSpanCountsRetriesAndThrottling(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	rec, ctx := telemetrytest.NewRecorder(t)
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded")})
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded")})
	en := e.engineWith(engine.Policy{Base: 100 * time.Millisecond, Rand: func() float64 { return 0 }})
	if _, err := en.Run(ctx, e.spec(256)); err != nil {
		t.Fatal(err)
	}
	step := rec.One(t, telemetry.SpanStep)
	step.RequireAttr(t, "step.retry.count", 2)
	step.RequireAttr(t, "step.throttled.count", 2)
	step.RequireAttr(t, "step.attempts", 3)
	step.RequireAttr(t, "step.retry.backoff_ms", 50+100)
	step.RequireAttr(t, "step.status", "CONFIRMED")
	retries := step.EventsNamed(telemetry.EventRetry)
	if len(retries) != 2 {
		t.Fatalf("retry events = %d", len(retries))
	}
	for i, ev := range retries {
		if ev.Attrs["attempt"].AsInt64() != int64(i+1) || ev.Attrs["error.class"].AsString() != telemetry.ClassThrottle ||
			ev.Attrs["backoff_ms"].AsInt64() != []int64{50, 100}[i] {
			t.Fatalf("retry event %d = %v", i, ev.Attrs)
		}
	}
	if got := len(step.EventsNamed(telemetry.EventThrottled)); got != 2 {
		t.Fatalf("throttled events = %d", got)
	}
}

func TestFailedStepEndsWithTheErrorClass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		err   error
		class string
	}{
		{"validation", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad")}, telemetry.ClassValidation},
		{"not found", &lambdatypes.ResourceNotFoundException{Message: aws.String("gone")}, telemetry.ClassNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			rec, ctx := telemetrytest.NewRecorder(t)
			e.lam.RejectNext("UpdateFunctionConfiguration", tc.err)
			if _, err := e.engine().Run(ctx, e.spec(256)); err == nil {
				t.Fatal("want an error")
			}
			step := rec.One(t, telemetry.SpanStep)
			step.RequireError(t, tc.class)
			step.RequireAttr(t, "step.status", "FAILED")
			child(t, rec, step, telemetry.SpanStepConfirm).RequireAttr(t, "db.transaction.items", 2)
		})
	}
}

func TestRetriesExhaustedEndsWithThrottle(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	rec, ctx := telemetrytest.NewRecorder(t)
	for range 2 {
		e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{})
	}
	if _, err := e.engineWith(engine.Policy{MaxAttempts: 2}).Run(ctx, e.spec(256)); !errors.Is(err, engine.ErrRetriesExhausted) {
		t.Fatalf("err = %v", err)
	}
	step := rec.One(t, telemetry.SpanStep)
	step.RequireError(t, telemetry.ClassThrottle)
	step.RequireAttr(t, "step.status", "FAILED")
	step.RequireAttr(t, "step.throttled.count", 2)
}

// An UNKNOWN step is a lost response whatever the transport said.
func TestUnknownStepIsClassifiedAsLostResponse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		reject error // nil: the fake loses the response after applying
	}{
		{"lost after applying", nil},
		{"connection reset", errors.New("read: connection reset by peer")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			rec, ctx := telemetrytest.NewRecorder(t)
			if tc.reject == nil {
				e.lam.LoseResponse("UpdateFunctionConfiguration", 1)
			} else {
				e.lam.RejectNext("UpdateFunctionConfiguration", tc.reject)
			}
			if _, err := e.engine().Run(ctx, e.spec(256)); !errors.Is(err, engine.ErrResultUnknown) {
				t.Fatalf("err = %v", err)
			}
			step := rec.One(t, telemetry.SpanStep)
			step.RequireError(t, telemetry.ClassLostResponse)
			step.RequireAttr(t, "step.status", "UNKNOWN")
		})
	}
}

func TestVerifySpanAndAlreadyAppliedEvent(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	rec, ctx := telemetrytest.NewRecorder(t)
	e.lam.LoseResponse("UpdateFunctionConfiguration", 1)
	spec := e.spec(256)
	spec.Verify = e.memoryIs(256)
	if _, err := e.engine().Run(ctx, spec); err != nil {
		t.Fatal(err)
	}
	step := rec.One(t, telemetry.SpanStep)
	step.RequireAttr(t, "step.status", "CONFIRMED")
	step.RequireAttr(t, "step.already_applied", true)
	verify := child(t, rec, step, telemetry.SpanStepVerify)
	if evs := verify.EventsNamed(telemetry.EventVerifyAlreadyDone); len(evs) != 1 || !evs[0].Attrs["step.already_applied"].AsBool() {
		t.Fatalf("events = %+v", verify.Events)
	}
	if got := len(rec.Named(telemetry.SpanStepConfirm)); got != 2 { // UNKNOWN, then CONFIRMED
		t.Fatalf("confirm phases = %d", got)
	}
}

func TestResolveOpensAStepSpanWithAVerifyChild(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.lease.guardErr = errors.New("guard")
	if _, err := e.engine().Run(t.Context(), e.spec(256)); err == nil {
		t.Fatal("want the guard error")
	}
	e.lease.guardErr = nil
	e.setMemory(256)(t.Context()) //nolint:errcheck // applied before the cut
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := e.engine().Resolve(ctx, engine.ResolveSpec{Function: fnName, Verify: e.memoryIs(256)}); err != nil {
		t.Fatal(err)
	}
	step := rec.One(t, telemetry.SpanStep)
	step.RequireAttr(t, "step.seq", 1)
	step.RequireAttr(t, "step.kind", "UPDATE_PUBLISHED_CONFIG")
	step.RequireAttr(t, "step.status", "CONFIRMED")
	child(t, rec, step, telemetry.SpanStepVerify)
	child(t, rec, step, telemetry.SpanStepConfirm)
}

func TestWaitPhaseFeedsTheStepResult(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	rec, ctx := telemetrytest.NewRecorder(t)
	spec := e.spec(256)
	inner := spec.Call
	spec.Call = func(c context.Context) (string, error) {
		wctx, done := engine.StartWait(c)
		_ = e.clock.Sleep(wctx, 2*time.Second) // the poll loop of a step type
		done(3, nil)
		return inner(c)
	}
	if _, err := e.engine().Run(ctx, spec); err != nil {
		t.Fatal(err)
	}
	step := rec.One(t, telemetry.SpanStep)
	step.RequireAttr(t, "step.wait_ms", 2000)
	step.RequireAttr(t, "step.wait.polls", 3)
	child(t, rec, step, telemetry.SpanStepWait)
}

func TestBlockedStepStartsNoSpan(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	en := e.engine()
	e.lam.LoseResponse("UpdateFunctionConfiguration", 1)
	if _, err := en.Run(t.Context(), e.spec(256)); err == nil {
		t.Fatal("want unknown")
	}
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := en.Run(ctx, e.spec(512)); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("err = %v", err)
	}
	if got := len(rec.Spans()); got != 0 {
		t.Fatalf("spans = %d, want none (nothing ran)", got)
	}
	if telemetry.ClassifyError(engine.ErrPreviousNotConfirmed) != telemetry.ClassValidation {
		t.Fatal("the gate error must classify as validation")
	}
}
