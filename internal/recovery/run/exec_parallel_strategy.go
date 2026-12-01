package run

import (
	"errors"
	"fmt"
	"time"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// The strategy plan in the parallel executor (design section 5, docs/recovery/STRATEGIES.md). Barrier B2: after B1 every
// function with traffic moves to the stage percentage together, ONE hold for the whole service (a non-mutating wait:
// SleepOrStop, with the renewer alive and the lease Guard before every ping), ONE batched GetMetricData for all the
// functions judged by metrics, one VALIDATE_STAGE row per function (the pings go to the NEW version by qualifier,
// never to the weighted alias), then the next percentage or 100%, then the bake. B2 is not a ledger step: a cut leaves
// no open row, every alias at the stage percentage, and resume repeats hold and evaluation.

// rolloutPlan builds the strategy.Plan of the run from Input.Resolved and the persisted traffic classes. nil when the
// run has no resolved rollout (the per-function Strategy of Input applies). A degraded plan runs as direct and says why.
func (x *executor) rolloutPlan(lanes []*laneSteps) (*strategy.Plan, error) {
	if x.r.in.Resolved == nil {
		return nil, nil
	}
	traffic := map[string]model.TrafficClass{}
	for _, l := range lanes {
		if _, ok := x.aliasStep(l.key); ok {
			traffic[l.key] = model.TrafficClass(x.baselines[l.key].Traffic)
		}
	}
	p, err := strategy.Default{}.Resolve(strategy.Input{Config: *x.r.in.Resolved, Traffic: traffic})
	if err != nil {
		return nil, err
	}
	if p.Degraded {
		x.forceDirect = true
		x.warn(fmt.Sprintf("rollout %s degraded to %s: %s", p.Requested, p.Strategy, p.Reason))
	}
	x.rplan = &p
	return &p, nil
}

// stagedKeys are the functions with an UPDATE_ALIAS, in lane order.
func (x *executor) stagedKeys(lanes []*laneSteps) []string {
	var keys []string
	for _, l := range lanes {
		if _, ok := x.aliasStep(l.key); ok {
			keys = append(keys, l.key)
		}
	}
	return keys
}

// splits says whether the function takes the intermediate percentages: an existing alias and no provisioned
// concurrency (which flips directly).
func (x *executor) splits(key string) (alias.Params, alias.Baseline, bool, error) {
	ps, ok := x.aliasStep(key)
	if !ok {
		return alias.Params{}, alias.Baseline{}, false, nil
	}
	p, b, err := x.params(ps)
	if err != nil {
		return p, b, false, err
	}
	return p, b, b.BlueVersion != "" && p.Strategy != deployer.RolloutStrategyDirect, nil
}

// moveTo moves the alias of one function to percent (below 100 only the functions that split; 100 moves everybody).
func (x *executor) moveTo(key string, percent int) error {
	p, b, splits, err := x.splits(key)
	if err != nil {
		return err
	}
	if percent < 100 && !splits {
		return nil
	}
	if x.kit.Alias == nil {
		return &MissingClientError{Kind: model.StepUpdateAlias, Client: "Lambda invoker and CloudWatch"}
	}
	m := alias.Move{Function: p.Function, Alias: p.Alias, Version: p.Version, GreenPercent: percent, From: b.BlueVersion, NoHealthcheck: !p.Health.Enabled}
	if percent < 100 {
		m.Blue = b.BlueVersion
	}
	x.markAttempt(key)
	x.mu.Lock()
	x.lastMove[key] = m
	x.mu.Unlock()
	_, merr := x.kit.Alias.MoveAlias(x.ctx, m)
	return x.rollbackIfMoved(key, p, b, merr)
}

// moveAll is the barrier: every function moves to percent in the pool.
func (x *executor) moveAll(keys []string, percent int) []laneFailure {
	return failures(keys, x.forEach(len(keys), true, func(i int) error {
		if err := x.moveTo(keys[i], percent); err != nil {
			x.noteFailedOf(keys[i])
			return err
		}
		return nil
	}))
}

// releaseStaged runs the stages of the plan, the 100 percent and the bake.
func (x *executor) releaseStaged(lanes []*laneSteps, rp *strategy.Plan) []laneFailure {
	keys := x.stagedKeys(lanes)
	for _, st := range rp.Stages {
		if f := x.moveAll(keys, st.Percent); len(f) > 0 {
			return f
		}
		part := x.splitting(keys)
		if f := x.sharedWindow(lanes, rp, st.Hold, st.Window, part); len(f) > 0 {
			return f
		}
	}
	if f := x.moveAll(keys, 100); len(f) > 0 {
		return f
	}
	// What follows the move in each lane (fields on the alias): the planned VALIDATE_STAGE is the shared window's.
	if f := x.runLanes(lanes, func(l *laneSteps) []PlanStep {
		var out []PlanStep
		seen := false
		for _, ps := range l.release {
			switch {
			case ps.Kind == model.StepUpdateAlias:
				seen = true
			case seen && ps.Kind != model.StepValidateStage:
				out = append(out, ps)
			}
		}
		return out
	}); len(f) > 0 {
		return f
	}
	if rp.Bake > 0 {
		return x.sharedWindow(lanes, rp, rp.Bake, true, nil)
	}
	return nil
}

// splitting are the keys that take the intermediate percentages.
func (x *executor) splitting(keys []string) []string {
	var out []string
	for _, k := range keys {
		if _, _, sp, err := x.splits(k); err == nil && sp {
			out = append(out, k)
		}
	}
	return out
}

// sharedWindow is ONE hold for the service (the pings every PingInterval go to the new versions by qualifier), then, when
// window is true, ONE batched read of the metrics of the functions judged by metrics and one VALIDATE_STAGE row per
// function. part nil means every function with an alias.
func (x *executor) sharedWindow(lanes []*laneSteps, rp *strategy.Plan, hold time.Duration, window bool, part []string) []laneFailure {
	if part == nil {
		part = x.stagedKeys(lanes)
	}
	if f := x.holdPings(part, hold, rp.PingInterval); len(f) > 0 {
		return f
	}
	if x.kit.Stopper.Stopped() || !window || x.kit.Alias == nil {
		return nil
	}
	reads := map[string]alias.WindowRead{}
	var qs []alias.WindowQuery
	for _, k := range part {
		if rp.Judge[k] != strategy.JudgeMetrics {
			continue
		}
		p, _, _, err := x.splits(k)
		if err != nil {
			return []laneFailure{{key: k, err: err}}
		}
		qs = append(qs, alias.WindowQuery{Function: p.Function, Version: p.Version})
	}
	if len(qs) > 0 {
		if err := x.kit.Engine.GuardCall(); err != nil {
			x.kit.Stopper.Set(err)
			return []laneFailure{{key: "", err: err}}
		}
		got, err := x.kit.Alias.ReadWindow(x.ctx, x.r.in.Alias, qs)
		if err != nil {
			err = &alias.ValidationError{Function: "service", Reason: "CloudWatch cannot be read; real traffic is not approved blind", Cause: err}
			x.kit.Stopper.Set(err)
			return []laneFailure{{key: "", err: err}}
		}
		reads = got
	}
	return failures(part, x.forEach(len(part), true, func(i int) error {
		p, b, _, err := x.splits(part[i])
		if err != nil {
			return err
		}
		var w *alias.WindowRead
		if rp.Judge[part[i]] == strategy.JudgeMetrics {
			r := reads[p.Function]
			w = &r
		}
		if err := x.rollbackIfMoved(part[i], p, b, x.kit.Alias.ValidateStageFromWindow(x.ctx, p, b, w)); err != nil {
			x.noteFailedOf(part[i])
			return err
		}
		return nil
	}))
}

// holdPings waits d once for the whole service; every interval the new version of each function is pinged by
// qualifier. Waiting does not mutate, so it gives way to the stop; the renewer keeps running meanwhile.
func (x *executor) holdPings(keys []string, d, interval time.Duration) []laneFailure {
	if interval <= 0 {
		interval = d
	}
	for elapsed := time.Duration(0); elapsed < d; {
		slice := min(interval, d-elapsed)
		if err := engine.SleepOrStop(x.ctx, x.r.clk, x.kit.Stopper, slice); err != nil {
			if errors.Is(err, engine.ErrStopped) {
				return nil
			}
			return []laneFailure{{key: "", err: err}}
		}
		elapsed += slice
		if elapsed >= d {
			break
		}
		if f := x.pingAll(keys); len(f) > 0 {
			return f
		}
	}
	return nil
}

// pingAll pings the NEW version of each function by qualifier, in the pool, behind the lease Guard.
func (x *executor) pingAll(keys []string) []laneFailure {
	if x.kit.Alias == nil {
		return nil
	}
	return failures(keys, x.forEach(len(keys), true, func(i int) error {
		p, _, _, err := x.splits(keys[i])
		if err != nil {
			return err
		}
		if !p.Health.Enabled {
			return nil
		}
		if err := x.kit.Engine.GuardCall(); err != nil {
			return err
		}
		return x.kit.Alias.Healthcheck(x.ctx, p, p.Version)
	}))
}
