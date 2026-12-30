package run

import (
	"context"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// A sub-step with a fixed wait of 10 s and 5 s of other time measures 15 s of wall time and 10 s of
// fixed wait. The limiter wait is process-wide, so the test does not assert it.
func TestTimeStepSplitsTheWallTimeIntoTheFixedWait(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_000_000, 0)}
	x := &executor{r: &runner{clk: c}}
	got := x.timeStep(func() {
		x.fixedWait(10 * time.Second)
		_ = c.Sleep(context.Background(), 10*time.Second)
		c.now = c.now.Add(5 * time.Second)
	})
	if got.wall != 15*time.Second || got.fixed != 10*time.Second {
		t.Fatalf("timeStep = wall %s fixed %s, want wall 15s fixed 10s", got.wall, got.fixed)
	}
}

// Without a runner clock the step still runs and the timing is zero.
func TestTimeStepWithoutAClockOnlyRunsTheStep(t *testing.T) {
	ran := false
	x := &executor{}
	if got := x.timeStep(func() { ran = true }); !ran || got != (finalTiming{}) {
		t.Fatalf("ran=%v timing=%+v, want ran and zero timing", ran, got)
	}
}

// The tail steps of one kind are one group: count, total, the slowest step and its function.
func TestTailStatsGroupsStepsOfOneKindAndKeepsTheSlowest(t *testing.T) {
	st := newTailStats()
	steps := []struct {
		fn   string
		wall time.Duration
	}{{"fa", time.Second}, {"fb", 3 * time.Second}, {"fc", 2 * time.Second}}
	for _, s := range steps {
		st.add(PlanStep{Kind: model.StepSyncTriggers, Function: s.fn}, finalTiming{wall: s.wall, fixed: time.Second})
	}
	st.add(PlanStep{Kind: model.StepDeleteFunction, Function: "fd"}, finalTiming{wall: time.Second})
	if len(st.kinds) != 2 {
		t.Fatalf("kinds = %v, want 2 groups", st.kinds)
	}
	g := st.by[model.StepSyncTriggers]
	if g.n != 3 || g.total != 6*time.Second || g.slowest != 3*time.Second || g.slowestFn != "fb" || g.fixed != 3*time.Second {
		t.Fatalf("group = %+v, want n=3 total=6s slowest=3s on fb fixed=3s", *g)
	}
}
