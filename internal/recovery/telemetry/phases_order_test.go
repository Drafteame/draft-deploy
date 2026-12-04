package telemetry_test

import (
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func requirePresent(t *testing.T, s telemetrytest.Span, key string) {
	t.Helper()
	if _, ok := s.Attrs[key]; !ok {
		t.Fatalf("%s has no %s (attrs %v)", s.Name, key, s.Attrs)
	}
}

// An HTTP API reconcile that runs before the rollout is told in the publish (where it happens), not in a finalize that would
// start before the publish; once the rollout has started it is the finalize's.
func TestReconcileBeforeTheRolloutIsAPublishContribution(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy, Service: "svc", Stage: "dev"}, "")
	_, end := telemetry.Start(ctx, telemetry.SpanPlan)
	end(nil)
	step := func(kind model.StepKind, fn string) {
		_, e := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: kind, Function: fn})
		time.Sleep(2 * time.Millisecond)
		e(nil)
	}
	step(model.StepReconcileHTTPAPI, "")
	step(model.StepPreflight, "f")
	step(model.StepReconcileHTTPAPI, "")
	endRun(nil)

	if got := len(rec.Named(telemetry.SpanPublish)); got != 1 {
		t.Fatalf("publish spans = %d: %s", got, rec.Tree())
	}
	pub := rec.One(t, telemetry.SpanPublish)
	requirePresent(t, pub, "publish.http_api.ms")
	fin := rec.One(t, telemetry.SpanFinalize)
	requirePresent(t, fin, "finalize.http_api.ms")
	prep := rec.One(t, telemetry.SpanPrepare)
	if !prep.End.Before(pub.Start) && !prep.End.Equal(pub.Start) {
		t.Fatalf("prepare ends %s after publish starts %s", prep.End, pub.Start)
	}
	if fin.Start.Before(pub.Start) {
		t.Fatalf("finalize starts before publish: %s", rec.Tree())
	}
}

// The published version stays on the function span even when a later step (the restore of a rollback) names the old one.
func TestFunctionKeepsThePublishedVersionAfterARollback(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy, Service: "svc", Stage: "dev"}, "")
	for _, v := range []string{"384", "384", "383"} { // publish, move, restore
		sctx, e := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateAlias, Function: "f"})
		telemetry.Annotate(sctx, telemetry.LambdaVersion(v))
		e(nil)
	}
	endRun(nil)
	rec.One(t, telemetry.SpanFunction).RequireAttr(t, "lambda.version", "384")
}

// deploy.prepare says where its time went, and what the observation waited for.
func TestPrepareReportsItsSubStepsAndTheObserveWait(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy, Service: "svc", Stage: "dev"}, "")
	_, e := telemetry.Start(ctx, telemetry.SpanObserve)
	time.Sleep(5 * time.Millisecond)
	e(nil)
	telemetry.ObserveRetry(ctx, 10*time.Second)
	telemetry.ObserveRetry(ctx, 10*time.Second)
	time.Sleep(5 * time.Millisecond) // nothing of the catalog runs
	_, e = telemetry.Start(ctx, telemetry.SpanPlan)
	e(nil)
	endRun(nil)

	p := rec.One(t, telemetry.SpanPrepare)
	requirePresent(t, p, "prepare.observe.ms")
	requirePresent(t, p, "prepare.untracked.ms")
	p.RequireAttr(t, "observe.retries", int64(2))
	p.RequireAttr(t, "observe.wait_ms", int64(20000))
}

// A stage covers its hold: from the traffic move to the decision.
func TestStageCoversItsHold(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy, Service: "svc", Stage: "dev"}, "")
	_, e := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepPreflight, Function: "f"})
	e(nil)
	moved := time.Now()
	time.Sleep(30 * time.Millisecond) // the hold
	sctx, endStage := telemetry.StartStage(ctx, telemetry.StageInfo{Percent: 10, Function: "f", Start: moved})
	_ = sctx
	endStage(nil)
	endRun(nil)

	st := rec.One(t, telemetry.SpanStage)
	if d := st.End.Sub(st.Start); d < 30*time.Millisecond {
		t.Fatalf("stage lasts %s, want at least its 30ms hold", d)
	}
	if st.Start.After(moved.Add(time.Millisecond)) {
		t.Fatalf("stage starts %s, after the move %s", st.Start, moved)
	}
}
