package telemetry_test

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// A renewal during the rollout is a counter of the phase that is running, never
// a span, and nothing hangs from the run span but the phases.
func TestLeaseRenewIsACounterNotASpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	sctx, endStep := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateAlias, Function: "api"})
	for range 3 {
		_, end := telemetry.Start(ctx, telemetry.SpanLeaseRenew)
		end(nil)
	}
	_ = sctx
	endStep(nil)
	endRun(nil)

	if got, want := rec.Tree(), "deploy\n  deploy.traffic_swap\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	rec.One(t, telemetry.SpanTrafficSwap).RequireAttr(t, "lease.renewals", int64(3))
}

// A failed publish step marks its function span; the run keeps no span per step.
func TestFailedStepMarksTheFunctionSpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	telemetry.SetFunctionClasses(ctx, map[string]string{"api": "CODE_ONLY"})
	_, endStep := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateCode, Function: "api"})
	endStep(errors.New("boom"))
	endRun(nil)

	fn := rec.One(t, telemetry.SpanFunction)
	fn.RequireAttr(t, "function.class", "CODE_ONLY")
	fn.RequireAttr(t, "error.message", "boom")
	fn.RequireAttr(t, "phase.steps", int64(1))
	if got, want := rec.Tree(), "deploy\n  deploy.publish\n    deploy.function\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
}

// What does not apply exports nothing: a run that only holds the lease has no
// publish, no rollout and no function span.
func TestPhasesThatDoNotApplyExportNoSpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	_, end := telemetry.Start(ctx, telemetry.SpanLeaseAcquire, telemetry.LeaseInfo{Outcome: telemetry.LeaseAcquired})
	end(nil)
	endRun(nil)
	if got, want := rec.Tree(), "deploy\n  deploy.prepare\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	rec.One(t, telemetry.SpanPrepare).RequireAttr(t, "lease.outcome", "acquired")
}

// The commands that are one short call keep their own span.
func TestCommandsWithoutStepsKeepTheirSpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	info := commonRun()
	info.Command = telemetry.CommandCancel
	ctx, endRun := telemetry.StartRun(ctx, info, "")
	_, end := telemetry.Start(ctx, telemetry.SpanCancel)
	end(nil)
	endRun(nil)
	if got, want := rec.Tree(), "deploy\n  recovery.cancel\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
}

// DRAFT_DEPLOY_OTEL_DETAIL=full brings back the fine grained spans.
func TestDetailEnvSelectsTheFullModel(t *testing.T) {
	t.Setenv("DRAFT_DEPLOY_OTEL_DETAIL", "full")
	rec, ctx := telemetrytest.NewEnvRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	_, endStep := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateCode, Function: "api"})
	endStep(nil)
	endRun(nil)
	if got, want := rec.Tree(), "deploy\n  recovery.step\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
}

// A stage that fails makes the rollout decision rollback; the percent stays on
// the stage, and health invokes are counted on the rollout without a span.
func TestFailedStageIsARollback(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	telemetry.Health(telemetry.PreflightHealth(ctx), true)
	sctx, endStage := telemetry.StartStage(ctx, telemetry.StageInfo{Percent: 25})
	telemetry.Health(sctx, true)
	telemetry.Health(sctx, false)
	endStage(errors.New("error rate too high"))
	endRun(nil)

	st := rec.One(t, telemetry.SpanStage)
	st.RequireAttr(t, "traffic.percent", int64(25))
	st.RequireAttr(t, "stage.kind", "step")
	st.RequireAttr(t, "error.message", "error rate too high")
	ro := rec.One(t, telemetry.SpanTrafficSwap)
	ro.RequireAttr(t, "rollout.decision", "rollback")
	ro.RequireAttr(t, "rollout.preflight.ok", int64(1))
	ro.RequireAttr(t, "rollout.pings.ok", int64(1))
	ro.RequireAttr(t, "rollout.pings.failed", int64(1))
}
