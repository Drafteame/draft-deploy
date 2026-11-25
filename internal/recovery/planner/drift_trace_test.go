package planner

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// driftPlan plays G1: it opens recovery.plan with the drift data, emits the
// event on drift and ends the span with the guard's error.
func driftPlan(t *testing.T, base *model.Snapshot, obs model.Snapshot) (*telemetrytest.Recorder, error) {
	t.Helper()
	rec, ctx := telemetrytest.NewRecorder(t)
	rep := DetectDrift(base, obs)
	info := DriftTraceInfo(rep)
	var err error
	ctx, end := telemetry.Start(ctx, telemetry.SpanPlan, info)
	if rep.Drifted() {
		telemetry.Event(ctx, telemetry.EventDriftDetected, info)
	}
	err = CheckDrift(base, obs)
	end(err)
	return rec, err
}

func TestDriftTraceNoDrift(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftBase())
	rec, err := driftPlan(t, &b, driftSnap(driftClone(driftBase())))
	if err != nil {
		t.Fatal(err)
	}
	sp := rec.One(t, telemetry.SpanPlan)
	sp.RequireAttr(t, "plan.drift.detected", false)
	sp.RequireNoAttr(t, "plan.drift.functions")
	if n := len(sp.EventsNamed(telemetry.EventDriftDetected)); n != 0 {
		t.Fatalf("drift.detected events = %d", n)
	}
}

func TestDriftTraceDetectedAndBlocking(t *testing.T) {
	t.Parallel()
	const secret = "SENTINEL-ENV-SECRET"
	base := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"b": driftBase(), "a": driftBase(), "c": driftBase()}}
	a := driftClone(driftBase())
	a.Published.MemoryMB = 1
	a.Published.Env["TOKEN"] = secret
	b := driftClone(driftBase())
	b.Tags["team"] = secret
	b.Published.Handler = "h"
	obs := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": a, "b": b, "c": driftClone(driftBase())}}

	rec, err := driftPlan(t, &base, obs)
	if !errors.Is(err, ErrDrift) {
		t.Fatalf("err = %v", err)
	}
	sp := rec.One(t, telemetry.SpanPlan)
	sp.RequireAttr(t, "plan.drift.detected", true)
	sp.RequireAttr(t, "plan.drift.functions", "a,b")
	sp.RequireError(t, telemetry.ClassConflict)
	evs := sp.EventsNamed(telemetry.EventDriftDetected)
	if len(evs) != 1 {
		t.Fatalf("drift.detected events = %d", len(evs))
	}
	// The report itself holds the env value only as "hidden"; the trace must
	// not hold a value from the derived configuration. (The sentinel in a tag
	// value stays out too: only function keys are exported.)
	telemetrytest.AssertNoValue(t, rec, "SENTINEL-ENV-SECRET")
}

func TestDriftTraceInfoIsSortedAndDistinct(t *testing.T) {
	t.Parallel()
	r := DriftReport{Drifts: []Drift{{Function: "z", Field: "a"}, {Function: "a", Field: "x"}, {Function: "a", Field: "y"}}}
	got := DriftTraceInfo(r)
	if !got.DriftDetected || !reflect.DeepEqual(got.DriftFunctions, []string{"a", "z"}) {
		t.Fatalf("info = %+v", got)
	}
	if got := DriftTraceInfo(DriftReport{}); got.DriftDetected || len(got.DriftFunctions) != 0 {
		t.Fatalf("empty info = %+v", got)
	}
}

func TestDriftErrorClasses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"drift", &DriftError{}, telemetry.ClassConflict},
		{"unstable", &UnstableError{}, telemetry.ClassConflict},
		{"no baseline", ErrNoBaseline, telemetry.ClassNotFound},
		{"not observed", &NotObservedError{Functions: []string{"a"}}, telemetry.ClassValidation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := telemetry.ClassifyError(tc.err); got != tc.want {
				t.Fatalf("class = %q, want %q", got, tc.want)
			}
		})
	}
}
