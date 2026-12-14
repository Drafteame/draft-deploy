package run

import (
	"context"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// Resume of a staged rollout (gradual). An older resume moved and validated function by function with the fixed
// window; this one derives the stage from AWS and runs the SAME shared hold as the uncut run (stageHold: one poll for the
// service, early decision, the cap, pings to the new versions by qualifier), then goes on to 100 percent and the rest
// exactly as the first run. The phases are those of the parallel executor (splitPlan); the steps that are not the
// release (build, the lane steps after the move, the tail) still go one at a time through resumeStep, so the per-step
// rules of resume (verify before resending, retry permission behind a FAILED row, reuse of the published version) hold.
// Stragglers of a cut (aliases not moved yet, or at an earlier stage) are moved to the current stage in the pool.

// resumeStaged is executeResume for a plan that stages (rp.Strategy is gradual).
func (x *executor) resumeStaged(pre []PlanStep, lanes []*laneSteps, tail []PlanStep, rp *strategy.Plan) (*Result, error) {
	x.parallel, x.resuming = true, true
	run := func(steps []PlanStep) error {
		for _, ps := range steps {
			if err := x.ctx.Err(); err != nil {
				return err
			}
			if err := x.enterPhase(ps.Kind); err != nil {
				return err
			}
			if err := x.resumeStep(ps, false); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run(pre); err != nil {
		return x.failStep(err)
	}
	for _, l := range lanes {
		if err := run(l.build); err != nil {
			x.noteFailedOf(l.key)
			return x.failStep(err)
		}
	}
	if err := x.ctx.Err(); err != nil {
		return x.fail(err)
	}
	if first, ok := firstOf(lanes, func(l *laneSteps) []PlanStep { return l.release }); ok {
		if err := x.enterPhase(first.Kind); err != nil {
			return x.fail(err)
		}
	}
	if f := x.releaseStaged(lanes, rp); len(f) > 0 {
		return x.failParallel(f)
	}
	if err := run(tail); err != nil {
		return x.failStep(err)
	}
	if err := x.ctx.Err(); err != nil {
		return x.fail(err)
	}
	x.applyLogRetention()
	x.prune()
	x.pruneSecrets()
	return x.closeResume()
}

// runRest runs the steps pick gives of every lane after the move to 100 percent. A resumed run does it one at a time
// through resumeStep (its retry permissions are per context); the first run, in the pool.
func (x *executor) runRest(lanes []*laneSteps, pick func(*laneSteps) []PlanStep) []laneFailure {
	if !x.resuming {
		return x.runLanes(lanes, pick)
	}
	for _, l := range lanes {
		for _, ps := range pick(l) {
			if err := x.ctx.Err(); err != nil {
				return []laneFailure{{key: l.key, err: err}}
			}
			if err := x.resumeStep(ps, false); err != nil {
				x.noteFailedOf(l.key)
				return []laneFailure{{key: l.key, err: err}}
			}
		}
	}
	return nil
}

// greenNow is the percent of traffic on the new version an alias has now: 0 not moved (or no alias yet), 100 fully
// moved, else the weight. Anything else (another version) is drift.
func (x *executor) greenNow(p alias.Params, b alias.Baseline) (float64, error) {
	cur, err := x.readAlias(p.Function)
	if err != nil {
		return 0, err
	}
	switch {
	case !cur.exists || (b.BlueVersion != "" && cur.version == b.BlueVersion && len(cur.weights) == 0):
		return 0, nil
	case cur.version == p.Version && len(cur.weights) == 0:
		return 100, nil
	case cur.version == p.Version && b.BlueVersion != "" && len(cur.weights) == 1:
		return 100 - 100*cur.weights[b.BlueVersion], nil
	}
	return 0, fmt.Errorf("%w: alias %s of %q serves %s (%v), neither the baseline version %q nor the published %q",
		alias.ErrAliasDrift, x.r.in.Alias, p.Function, cur.version, cur.weights, b.BlueVersion, p.Version)
}

// resumeStageStart is the index of the stage the resumed run is in, derived from AWS: for each function that splits, the
// first stage at or above its current percent; the run resumes at the highest (the others are stragglers moved up to it).
// A function already at 100 percent means every stage was passed: len(rp.Stages). Nobody moved: the first stage.
func (x *executor) resumeStageStart(rp *strategy.Plan, keys []string) (int, error) {
	start := 0
	for _, k := range x.splitting(keys) {
		p, b, _, err := x.splits(k)
		if err != nil {
			return 0, err
		}
		g, err := x.greenNow(p, b)
		if err != nil {
			return 0, err
		}
		i := 0
		for i < len(rp.Stages) && float64(rp.Stages[i].Percent) < g-1e-6 {
			i++
		}
		start = max(start, i)
	}
	return start, nil
}

// alreadyMoved is true when the alias is already at percent or beyond (nothing to send: X6 refuses a move whose From is no
// longer live); the function is marked as attempted so a failure restores it.
func (x *executor) alreadyMoved(key string, p alias.Params, b alias.Baseline, percent int) (bool, error) {
	g, err := x.greenNow(p, b)
	if err != nil {
		return false, err
	}
	if g > 0 && g >= float64(percent)-1e-6 {
		x.markAttempt(key)
		return true, nil
	}
	return false, nil
}

// stageCtx is the context of the VALIDATE_STAGE row of a function: in a resumed run, behind a FAILED VALIDATE_STAGE row of
// its lane the engine gives the retry permission (as resumeStep does for the sequential resume).
func (x *executor) stageCtx(key string) context.Context {
	if x.resuming {
		if last, ok := x.kit.Engine.LastOf(key); ok && last.Status == model.StepFailed && last.Kind == model.StepValidateStage {
			return engine.AllowAfterFailed(x.ctx)
		}
	}
	return x.ctx
}
