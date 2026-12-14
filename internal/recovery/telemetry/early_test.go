package telemetry_test

import (
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// deploy starts when the command starts, not when the run reads its state, and what ran before (preflight, package) hangs from it
// with its own start and end.
func TestDeployStartsAtTheMarkAndCarriesTheEarlyPhases(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	before := time.Now()
	ctx = telemetry.WithEarly(ctx)
	time.Sleep(15 * time.Millisecond)
	p0 := time.Now()
	time.Sleep(10 * time.Millisecond)
	p1 := time.Now()
	telemetry.EarlyPhase(ctx, telemetry.SpanPreflight, p0, p1)
	time.Sleep(10 * time.Millisecond)
	telemetry.EarlyPhase(ctx, telemetry.SpanPackage, p1, time.Now())
	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	endRun(nil)

	run := rec.One(t, telemetry.SpanRun)
	if run.Start.After(p0) || run.Start.Before(before) {
		t.Fatalf("deploy starts at %s, want the mark (between %s and %s)", run.Start, before, p0)
	}
	if got, want := rec.Tree(), "deploy\n  deploy.package\n  deploy.preflight\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	pre := rec.One(t, telemetry.SpanPreflight)
	if !pre.Start.Equal(p0) || !pre.End.Equal(p1) {
		t.Fatalf("preflight %s..%s, want %s..%s", pre.Start, pre.End, p0, p1)
	}
	if run.End.Before(rec.One(t, telemetry.SpanPackage).End) {
		t.Fatal("deploy ends before its package")
	}
}

// The early phases belong to one run: a second run from the same context starts when it starts and has none.
func TestEarlyPhasesAreTakenOnce(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx = telemetry.WithEarly(ctx)
	telemetry.EarlyPhase(ctx, telemetry.SpanPreflight, time.Now(), time.Now())
	_, end1 := telemetry.StartRun(ctx, commonRun(), "")
	end1(nil)
	_, end2 := telemetry.StartRun(ctx, commonRun(), "")
	end2(nil)
	if n := len(rec.Named(telemetry.SpanPreflight)); n != 1 {
		t.Fatalf("preflight spans = %d, want 1", n)
	}
}

// The link to the first run reaches the exporter on a run that started early.
func TestResumedRunStartedEarlyKeepsItsLink(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	first, endFirst := telemetry.StartRun(ctx, commonRun(), "")
	tp := telemetry.TraceParent(first)
	endFirst(nil)

	_, end := telemetry.StartRun(telemetry.WithEarly(ctx), commonRun(), tp)
	end(nil)
	runs := rec.Named(telemetry.SpanRun)
	if len(runs) != 2 || len(runs[1].Links) != 1 || runs[1].Links[0].SpanContext.TraceID().String() != runs[0].TraceID {
		t.Fatalf("the resumed run must link to the first one: %+v", runs)
	}
	runs[1].RequireAttr(t, "deploy.resumed", true)
}

// A deploy that gets live says when: the attribute is the time from its start to the last alias at 100%, and deploy.live is an
// event at that instant.
func TestLiveDeployReportsTimeToLive(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx = telemetry.WithEarly(ctx)
	time.Sleep(20 * time.Millisecond)
	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	telemetry.AliasAtHundred(ctx)
	time.Sleep(5 * time.Millisecond)
	telemetry.AliasAtHundred(ctx) // the last one is the one that counts
	liveAt := time.Now()
	time.Sleep(20 * time.Millisecond) // the bake, the finalize: after live
	telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeSucceeded})
	endRun(nil)

	run := rec.One(t, telemetry.SpanRun)
	ms := run.Attrs["deploy.time_to_live_ms"].AsInt64()
	if got, max := time.Duration(ms)*time.Millisecond, liveAt.Sub(run.Start); got < 20*time.Millisecond || got > max {
		t.Fatalf("time_to_live = %s, want at least the 20ms before the run and at most %s", got, max)
	}
	evs := run.EventsNamed(telemetry.EventLive)
	if len(evs) != 1 {
		t.Fatalf("deploy.live events = %d, want 1", len(evs))
	}
	if d := evs[0].Time.Sub(run.Start).Milliseconds(); d != ms {
		t.Fatalf("deploy.live at +%dms, time_to_live_ms = %d: they must be the same instant", d, ms)
	}
}

// A deploy that does not get live puts no value: neither the attribute nor the event, whatever alias moved before it failed.
func TestDeployThatIsNotLiveHasNoTimeToLive(t *testing.T) {
	t.Parallel()
	for name, res := range map[string]telemetry.RunResult{
		"failed":  {Outcome: telemetry.OutcomeFailed},
		"blocked": {Outcome: telemetry.OutcomeBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec, ctx := telemetrytest.NewPhasesRecorder(t)
			ctx, endRun := telemetry.StartRun(telemetry.WithEarly(ctx), commonRun(), "")
			telemetry.AliasAtHundred(ctx) // moved, then the validation failed and it went back
			telemetry.FinishRun(ctx, res)
			endRun(nil)
			run := rec.One(t, telemetry.SpanRun)
			run.RequireNoAttr(t, "deploy.time_to_live_ms")
			if n := len(run.EventsNamed(telemetry.EventLive)); n != 0 {
				t.Fatalf("deploy.live events = %d, want none", n)
			}
		})
	}
}

// A deploy that moved no alias (nothing changed) was never "live" in this sense: no value.
func TestDeployWithNoAliasMoveHasNoTimeToLive(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeSucceeded})
	endRun(nil)
	rec.One(t, telemetry.SpanRun).RequireNoAttr(t, "deploy.time_to_live_ms")
}
