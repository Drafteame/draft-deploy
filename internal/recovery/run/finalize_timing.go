package run

import (
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// timedFinal runs one sub-step of the finalize phase (a tail step, the prune, the final observation, the
// close) and logs its wall time, the fixed waits the code slept on (x.finFixed) and the time its calls waited
// at the limiter. The limiter wait is summed over parallel calls, so it can exceed the wall time and is not
// subtracted from it.
func (x *executor) timedFinal(name string, fn func() error) error {
	if x.r == nil || x.r.clk == nil || x.r.prog == nil {
		return fn()
	}
	start := x.r.clk.Now()
	limiter := lambdaclient.Waited()
	fixed := x.finFixed
	err := fn()
	wall := x.r.clk.Now().Sub(start)
	lim := lambdaclient.Waited() - limiter
	fix := x.finFixed - fixed
	x.r.prog.note(telemetry.SpanFinalize, "%s in %s (fixed wait %s, limiter wait %s summed over parallel calls)",
		name, secs(wall), secs(fix), secs(lim))
	return err
}

// fixedWait is a sleep the code chooses (not a limiter wait): it is counted for the split of timedFinal.
func (x *executor) fixedWait(d time.Duration) { x.finFixed += d }
