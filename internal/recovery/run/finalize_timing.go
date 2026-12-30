package run

import (
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// finalTiming is what one finalize sub-step took: its wall time, the fixed waits the code slept on
// (x.finFixed) and the time its calls waited at the limiter. The limiter wait is summed over parallel
// calls, so it can exceed the wall time and is not subtracted from it.
type finalTiming struct{ wall, fixed, limiter time.Duration }

// timeStep runs fn and returns what it took. Without a runner clock (tests that build a bare executor)
// it only runs fn.
func (x *executor) timeStep(fn func()) finalTiming {
	if x.r == nil || x.r.clk == nil {
		fn()
		return finalTiming{}
	}
	start := x.r.clk.Now()
	limiter := lambdaclient.Waited()
	fixed := x.finFixed
	fn()
	return finalTiming{
		wall:    x.r.clk.Now().Sub(start),
		fixed:   x.finFixed - fixed,
		limiter: lambdaclient.Waited() - limiter,
	}
}

// timedFinal runs one finalize sub-step (log retention, prune, prune secrets, final observation, close)
// and logs its timing.
func (x *executor) timedFinal(name string, fn func()) {
	t := x.timeStep(fn)
	if x.r == nil || x.r.prog == nil {
		return
	}
	x.r.prog.note(telemetry.SpanFinalize, "%s in %s (fixed wait %s, limiter wait %s summed over parallel calls)",
		name, secs(t.wall), secs(t.fixed), secs(t.limiter))
}

// tailStats groups the tail steps (SYNC_TRIGGERS, DELETE_FUNCTION, ...) by kind, so a run with many triggers
// logs one line per kind: count, total, the slowest step and the waits, not one line per step.
type tailStats struct {
	kinds []model.StepKind // first-seen order
	by    map[model.StepKind]*tailGroup
}

type tailGroup struct {
	n                  int
	total, slowest     time.Duration
	slowestFn          string
	fixed, limiterWait time.Duration
}

func newTailStats() *tailStats {
	return &tailStats{by: map[model.StepKind]*tailGroup{}}
}

// add records one tail step and its timing.
func (s *tailStats) add(ps PlanStep, t finalTiming) {
	g := s.by[ps.Kind]
	if g == nil {
		g = &tailGroup{}
		s.by[ps.Kind] = g
		s.kinds = append(s.kinds, ps.Kind)
	}
	g.n++
	g.total += t.wall
	g.fixed += t.fixed
	g.limiterWait += t.limiter
	if t.wall > g.slowest {
		g.slowest, g.slowestFn = t.wall, ps.Function
	}
}

// log writes one line per kind.
func (s *tailStats) log(x *executor) {
	if x.r == nil || x.r.prog == nil {
		return
	}
	for _, k := range s.kinds {
		g := s.by[k]
		x.r.prog.note(telemetry.SpanFinalize,
			"%s: %d steps, total %s, slowest %s on %q (fixed wait %s, limiter wait %s summed over parallel calls)",
			k, g.n, secs(g.total), secs(g.slowest), g.slowestFn, secs(g.fixed), secs(g.limiterWait))
	}
}

// fixedWait is a sleep the code chooses (not a limiter wait): it is counted for the split of timeStep.
func (x *executor) fixedWait(d time.Duration) { x.finFixed += d }
