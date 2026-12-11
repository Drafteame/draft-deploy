package telemetry_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func commonRun() telemetry.RunInfo {
	return telemetry.RunInfo{
		Command:        telemetry.CommandDeploy,
		Service:        "platform-test",
		Stage:          "dev",
		OpID:           "op-42",
		OpKind:         model.OpKindDeploy,
		Direction:      model.DirectionForward,
		RequestHash:    "abc123",
		ReleaseID:      "sha-1",
		BaseGeneration: 12,
		LeaseEpoch:     7,
		RunAttempt:     2,
		FunctionsCount: 14,
		StepsCount:     31,
	}
}

func TestStepSpanCarriesCommonAttributes(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)

	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	telemetry.UpdateRun(ctx, telemetry.RunInfo{ClosedGeneration: 13})
	stepCtx, endStep := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 3, Kind: model.StepUpdateCode, Function: "api"})
	_ = stepCtx
	endStep(nil)
	endRun(nil)

	step := rec.One(t, telemetry.SpanStep)
	run := rec.One(t, telemetry.SpanRun)
	want := map[string]any{
		"deploy.command": "deploy", "deploy.service": "platform-test", "deploy.stage": "dev",
		"deploy.op.id": "op-42", "deploy.op.kind": "DEPLOY", "deploy.op.direction": "FORWARD",
		"deploy.request.hash": "abc123", "deploy.release.id": "sha-1",
		"deploy.generation.base": int64(12), "deploy.generation.closed": int64(13),
		"deploy.lease.epoch": int64(7), "deploy.run.attempt": int64(2), "deploy.resumed": false,
		"deploy.functions.count": int64(14), "deploy.steps.count": int64(31),
	}
	for k, v := range want {
		step.RequireAttr(t, k, v)
		run.RequireAttr(t, k, v)
	}
	step.RequireAttr(t, "step.seq", int64(3))
	step.RequireAttr(t, "step.kind", "UPDATE_CODE")
	step.RequireAttr(t, "step.function", "api")
	if step.ParentID != run.SpanID {
		t.Fatalf("step parent = %s, want the run %s", step.ParentID, run.SpanID)
	}
}

func TestSetErrorMatchesDatadogConvention(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)

	_, end := telemetry.Start(ctx, telemetry.SpanPlan)
	end(fmt.Errorf("calling lambda: %w", errThrottle()))

	s := rec.One(t, telemetry.SpanPlan)
	if s.StatusCode != codes.Error {
		t.Fatalf("status = %v, want Error", s.StatusCode)
	}
	s.RequireAttr(t, "error.type", "*fmt.wrapError")
	s.RequireAttr(t, "error.class", "throttle")
	if msg := s.String("error.message"); !strings.Contains(msg, "calling lambda") {
		t.Fatalf("error.message = %q", msg)
	}
	if st := s.String("error.stack"); !strings.Contains(st, "goroutine") {
		t.Fatalf("error.stack = %q, want a runtime stack", st)
	}
	for _, ev := range s.Events {
		if ev.Name == "exception" {
			t.Fatal("RecordError must never be used: found an exception event")
		}
	}
}

func TestClassifyErrorIsClosedEnum(t *testing.T) {
	t.Parallel()
	for _, tc := range classifyCases() {
		got := telemetry.ClassifyError(tc.err)
		if got != tc.want {
			t.Errorf("%s: ClassifyError = %q, want %q", tc.name, got, tc.want)
		}
		if !telemetry.IsClass(got) {
			t.Errorf("%s: %q is outside the closed enum", tc.name, got)
		}
	}
	if got := telemetry.ClassifyError(nil); got != "" {
		t.Errorf("nil error classified as %q, want empty", got)
	}
}

// Not parallel: testing.AllocsPerRun forbids it. No test installs a global
// provider, so the global one stays the no-op.
func TestTelemetryIsNoopWithoutProvider(t *testing.T) {
	// No recorder, no provider: the global provider is a no-op.
	ctx := context.Background()
	for range 3 {
		rctx, endRun := telemetry.StartRun(ctx, commonRun(), "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
		sctx, endStep := telemetry.StartStep(rctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateCode, Function: "f"})
		pctx, endPhase := telemetry.Phase(sctx, telemetry.PhaseIntent)
		telemetry.Annotate(pctx, telemetry.StepResult{Status: model.StepConfirmed})
		telemetry.Event(pctx, telemetry.EventRetry, telemetry.Attempt(2))
		telemetry.UpdateRun(rctx, telemetry.RunInfo{LeaseEpoch: 9})
		telemetry.FinishRun(rctx, telemetry.RunResult{Outcome: telemetry.OutcomeSucceeded})
		endPhase(errors.New("boom"))
		endStep(errors.New("boom"))
		endRun(nil)
		if id := telemetry.TraceID(rctx); id != "" {
			t.Fatalf("TraceID = %q without a provider", id)
		}
		if tp := telemetry.TraceParent(rctx); tp != "" {
			t.Fatalf("TraceParent = %q without a provider", tp)
		}
		if f := telemetry.LogFields(rctx); f != nil {
			t.Fatalf("LogFields = %v without a provider", f)
		}
	}
	_, end := telemetry.Start(ctx, telemetry.SpanPlan)
	boom := errors.New("x")
	if allocs := testing.AllocsPerRun(100, func() { end(boom) }); allocs != 0 {
		t.Fatalf("no-op end allocates: %v", allocs)
	}
}

// The fine grained spans are recovery.*; the phase model is deploy and deploy.<phase>.
var spanNameRE = regexp.MustCompile(`^(recovery(\.[a-z]+)+|deploy(\.[a-z_]+)?)$`)

func TestSpanNamesContainNoVariableData(t *testing.T) {
	t.Parallel()
	for _, n := range telemetry.SpanNames() {
		if !spanNameRE.MatchString(n.String()) {
			t.Errorf("span name %q looks variable: want %s", n, spanNameRE)
		}
	}
}
