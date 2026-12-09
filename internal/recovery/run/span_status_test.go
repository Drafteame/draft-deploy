package run

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// The deploy span is red (status Error) for a failure and for a cut in the middle of a step, and it is NOT red for a tidy cancel: a
// run stopped from outside at a clean cut ends with deploy.outcome=interrupted and no error status, so it does not count as a
// failure in Datadog. The spans are the ones of a real recorder.

func TestRolledBackDeploySpanIsAnError(t *testing.T) {
	e, h := cbvService(t)
	cw := &cbvMetrics{answer: func(metric, version string) (float64, int, error) {
		if version == "2" {
			return 0, 0, errors.New("cloudwatch: i/o timeout")
		}
		return cbvTraffic(0).answer(metric, version)
	}}
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	rec, ctx := telemetrytest.NewRecorder(t)
	_, err := Deploy(ctx, e.cbvDeps(cw), in)
	var rb *RolledBackError
	if !errors.As(err, &rb) {
		t.Fatalf("err = %v, want a rollback", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	if run.StatusCode != codes.Error {
		t.Fatalf("deploy status = %v, want Error", run.StatusCode)
	}
	run.RequireAttr(t, "deploy.outcome", "rolled_back")
}

func TestFailedDeploySpanIsAnError(t *testing.T) {
	e, h := cbvService(t)
	e.failHealth("a", "2")
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	rec, ctx := telemetrytest.NewRecorder(t)
	_, err := Deploy(ctx, e.cbvDeps(cbvTraffic(0)), in)
	if err == nil {
		t.Fatal("the deploy did not fail")
	}
	run := rec.One(t, telemetry.SpanRun)
	if run.StatusCode != codes.Error {
		t.Fatalf("deploy status = %v, want Error", run.StatusCode)
	}
	run.RequireAttr(t, "deploy.outcome", "failed")
}

// stoppedRolloutSpans is stoppedRollout with a real span recorder: the work context is canceled the way arm says.
func stoppedRolloutSpans(t *testing.T, arm func(d *Deps, cancel context.CancelFunc)) (*telemetrytest.Recorder, error) {
	t.Helper()
	_, in, _, d := pollService(t, 1, "dev", healthy(30*time.Second))
	rec, ctx := telemetrytest.NewRecorder(t)
	cctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	arm(&d, cancel)
	_, err := Deploy(cctx, d, in)
	return rec, err
}

func TestCleanInterruptDeploySpanIsNotAnError(t *testing.T) {
	rec, err := stoppedRolloutSpans(t, func(d *Deps, cancel context.CancelFunc) {
		sleep := d.Sleep
		d.Sleep = func(c context.Context, dur time.Duration) error { cancel(); return sleep(c, dur) }
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the interruption", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	if run.StatusCode == codes.Error {
		t.Fatalf("deploy status = Error (%q), want none: a clean interrupt is not a failure", run.StatusDescription)
	}
	run.RequireAttr(t, "deploy.outcome", "interrupted")
	run.RequireAttr(t, "deploy.error.id", "interrupted") // the catalog message is still on the span
}

func TestDirtyCutDeploySpanStaysAnError(t *testing.T) {
	rec, err := stoppedRolloutSpans(t, func(d *Deps, cancel context.CancelFunc) {
		d.Clients.Lambda = &failAliasMove{Lambda: d.Clients.Lambda, cancel: cancel}
	})
	var be *BlockedError
	if !errors.As(err, &be) {
		t.Fatalf("err = %v, want the operation blocked", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	if run.StatusCode != codes.Error {
		t.Fatalf("deploy status = %v, want Error for a cut in the middle of a step", run.StatusCode)
	}
	run.RequireAttr(t, "deploy.outcome", "blocked")
	run.RequireAttr(t, "deploy.error.id", "blocked.rollback_failed")
}

// No span at all of a clean interrupt has error status (the deploy span, the phases, the stage, the steps), with the spans of both
// recorders (the legacy tree and the phases tree) and with one and several functions; the dirty cut still has the deploy span in error.
func TestCleanInterruptLeavesNoSpanInError(t *testing.T) {
	for _, phases := range []bool{false, true} {
		for _, n := range []int{1, 2} {
			_, in, _, d := pollService(t, n, "dev", healthy(30*time.Second))
			rec, ctx := telemetrytest.NewRecorder(t)
			if phases {
				rec, ctx = telemetrytest.NewPhasesRecorder(t)
			}
			cctx, cancel := context.WithCancel(ctx)
			sleep := d.Sleep
			d.Sleep = func(c context.Context, dur time.Duration) error { cancel(); return sleep(c, dur) }
			if _, err := Deploy(cctx, d, in); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want the interruption", err)
			}
			cancel()
			spans := rec.Spans()
			if len(spans) < 2 {
				t.Fatalf("only %d spans recorded", len(spans))
			}
			for _, s := range spans {
				if s.StatusCode == codes.Error {
					t.Errorf("phases=%v functions=%d: span %q has error status (%s) after a clean interrupt", phases, n, s.Name, s.StatusDescription)
				}
			}
		}
	}
}

func TestDirtyCutKeepsTheDeploySpanInErrorAmongAllSpans(t *testing.T) {
	rec, _ := stoppedRolloutSpans(t, func(d *Deps, cancel context.CancelFunc) {
		d.Clients.Lambda = &failAliasMove{Lambda: d.Clients.Lambda, cancel: cancel}
	})
	errs := 0
	for _, s := range rec.Spans() {
		if s.StatusCode == codes.Error {
			errs++
		}
	}
	if errs == 0 {
		t.Fatal("no span is in error after a cut in the middle of a step")
	}
}
