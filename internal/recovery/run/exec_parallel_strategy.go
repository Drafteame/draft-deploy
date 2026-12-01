package run

import (
	"errors"
	"fmt"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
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
	if x.resuming {
		if done, err := x.alreadyMoved(key, p, b, percent); done || err != nil {
			return err
		}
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
	start := 0
	if !x.resuming {
		x.planSince = x.r.clk.Now() // the cumulative judgment reads from before the first stage's move
	}
	if x.resuming {
		var err error
		if start, err = x.resumeStageStart(rp, keys); err != nil {
			return []laneFailure{{key: "", err: err}}
		}
	}
	for _, st := range rp.Stages[min(start, len(rp.Stages)):] {
		if f := x.moveAll(keys, st.Percent); len(f) > 0 {
			return f
		}
		part := x.splitting(keys)
		if f := x.stageHold(lanes, rp, st, part); len(f) > 0 {
			return f
		}
	}
	if f := x.moveAll(keys, 100); len(f) > 0 {
		return f
	}
	// What follows the move in each lane (fields on the alias): the planned VALIDATE_STAGE is the shared window's.
	if f := x.runRest(lanes, func(l *laneSteps) []PlanStep {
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
		if err := x.rollbackIfMoved(part[i], p, b, x.kit.Alias.ValidateStageFromWindow(x.stageCtx(part[i]), p, b, w)); err != nil {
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

// polled is what the hold of a stage knows about the new version of one function judged by metrics.
type polled struct {
	key, function string
	read          alias.WindowRead
	decided       bool
	// first and min are the seconds since the alias move at the poll that first saw a datapoint, and the minimum of
	// invocations; -1 while not seen.
	first, min int
}

// stageHold is the hold of ONE stage for the whole service, and it does not wait a fixed time. Every plan.PollInterval it
// reads the metrics of the new version of the functions judged by metrics (ONE batched GetMetricData for all of them) and
// decides as soon as each has accumulated plan.MinInvocations invocations: the hold ends when every one is decided (or
// when one is decided bad: no reason to wait), not at the cap. st.Hold is the CAP. At the cap, a function that has not
// accumulated enough data fails closed in a strict stage and is "inconclusive" in dev and feature (judged by the pings
// only, with a warning). The pings of the new versions keep running by qualifier during the hold. Functions judged by
// the healthcheck only (low traffic) are never waited for. In a progressive plan the FIRST stage also outlasts its hold until
// every function judged by metrics has shown its first datapoint, at most strategy.FirstDatapointMaxWait after its move (the
// poll that first sees the data is judged before the stage can end). Then ONE VALIDATE_STAGE row per function.
func (x *executor) stageHold(lanes []*laneSteps, rp *strategy.Plan, st strategy.Stage, part []string) []laneFailure {
	began := x.holdStart(part, st.Percent)
	spent := max(x.r.clk.Now().Sub(began), 0)
	if !st.Window || x.kit.Alias == nil {
		return x.sharedWindow(lanes, rp, max(st.Hold-spent, 0), false, part)
	}
	// A progressive plan (gradual) judges CUMULATIVELY: every function (low traffic ones too, for "any error") is read from the
	// first stage's move in every stage, each stage dwells its whole hold, and the rate is judged over complete buckets once
	// they hold the minimum invocations. A canary is one shared stage that ends as soon as every function is decided.
	cumulative := rp.Strategy == config.StrategyGradual
	var ps []*polled
	byKey := map[string]*polled{}
	for _, k := range part {
		if !cumulative && rp.Judge[k] != strategy.JudgeMetrics {
			continue
		}
		p, _, _, err := x.splits(k)
		if err != nil {
			return []laneFailure{{key: k, err: err}}
		}
		pl := &polled{key: k, function: p.Function, first: -1, min: -1}
		ps, byKey[k] = append(ps, pl), pl
	}
	since := began
	if cumulative {
		since = x.cumulativeSince(rp, part, began)
	}
	poll, pingEvery := rp.PollInterval, rp.PingInterval
	if poll <= 0 {
		poll = st.Hold
	}
	if pingEvery <= 0 {
		pingEvery = st.Hold
	}
	// The first stage of a progressive plan does not end at its hold until every function judged by metrics has shown its first
	// datapoint, at most strategy.FirstDatapointMaxWait after the move (a hold longer than that dominates). Later stages and
	// functions judged by the healthcheck only never wait.
	awaitFirst := cumulative && len(rp.Stages) > 0 && st.Percent == rp.Stages[0].Percent
	end := func() time.Duration {
		if awaitFirst {
			for _, pl := range ps {
				if pl.first < 0 && rp.Judge[pl.key] == strategy.JudgeMetrics {
					return max(st.Hold, strategy.FirstDatapointMaxWait)
				}
			}
		}
		return st.Hold
	}
	bad := false
	reads := 0 // polls of this stage that read CloudWatch
	// A resumed hold has already run for `spent`; when the cap passed while nobody was holding, one last poll still reads what the
	// new versions accumulated before judging.
	for elapsed, lastPing, last := spent, spent, spent == 0; (elapsed < end() || !last) && !bad; last = true {
		slice := max(min(poll, end()-elapsed), 0)
		if slice > 0 {
			if err := engine.SleepOrStop(x.ctx, x.r.clk, x.kit.Stopper, slice); err != nil {
				if errors.Is(err, engine.ErrStopped) {
					return nil
				}
				return []laneFailure{{key: "", err: err}}
			}
		}
		elapsed += slice
		if elapsed < end() && elapsed-lastPing >= pingEvery {
			lastPing = elapsed
			if f := x.pingAll(part); len(f) > 0 {
				return f
			}
		}
		var open []*polled
		for _, pl := range ps {
			if !pl.decided {
				open = append(open, pl)
			}
		}
		if cumulative {
			open = ps // every function is read at every poll: the counters only grow and a later stage can still fail
		}
		if len(open) == 0 {
			break
		}
		if err := x.kit.Engine.GuardCall(); err != nil {
			x.kit.Stopper.Set(err)
			return []laneFailure{{key: "", err: err}}
		}
		qs := make([]alias.WindowQuery, len(open))
		for i, pl := range open {
			p, b, _, _ := x.splits(pl.key)
			qs[i] = alias.WindowQuery{Function: pl.function, Version: p.Version}
			if cumulative {
				qs[i].Blue = b.BlueVersion // the old version over the same range, in the same batched call
			}
		}
		now := x.r.clk.Now()
		var got map[string]alias.WindowRead
		var err error
		if cumulative {
			var through time.Time // strict: only the buckets that are complete by the ingestion latency count for the rate
			if rp.Strict {
				through = now.Add(-strategy.IngestionBucketCompleteP95)
			}
			got, err = x.kit.Alias.ReadCumulative(x.ctx, x.r.in.Alias, qs, since, now, through)
		} else {
			got, err = x.kit.Alias.ReadSince(x.ctx, x.r.in.Alias, qs, since, now)
		}
		if err != nil {
			// One failed poll is not a verdict: the next one reads the same cumulative range. What cannot be read by the
			// cap is judged like no data.
			continue
		}
		reads++
		sec := int(now.Sub(since).Round(time.Second) / time.Second)
		done := true
		for _, pl := range open {
			pl.read = got[pl.function]
			if pl.first < 0 && (pl.read.Datapoints > 0 || pl.read.Invocations > 0) {
				pl.first = sec
			}
			if cumulative {
				pl.read.Min = rp.MinInvocations
				if pl.read.Judgeable() && pl.min < 0 {
					pl.min = sec
				}
				if pl.read.Failing(rp.Judge[pl.key] != strategy.JudgeMetrics, rp.ErrorThreshold) {
					bad = true
				}
				done = false // a stage of a progressive plan dwells its whole hold
				continue
			}
			if pl.read.Invocations >= rp.MinInvocations && pl.read.Datapoints > 0 {
				pl.decided, pl.min = true, sec
				if pl.read.Invocations > 0 && pl.read.Errors/pl.read.Invocations > rp.ErrorThreshold {
					bad = true
				}
			} else {
				done = false
			}
		}
		if done {
			break
		}
	}
	if x.kit.Stopper.Stopped() {
		return nil
	}
	if cumulative && reads == 0 && len(ps) > 0 && rp.Strict {
		err := &alias.ValidationError{Function: "service", Reason: "CloudWatch cannot be read; real traffic is not approved blind"}
		x.kit.Stopper.Set(err)
		return []laneFailure{{key: "", err: err}}
	}
	for _, pl := range ps {
		line := fmt.Sprintf("canary-metrics function=%s firstDatapointAfterSec=%s minInvocationsAfterSec=%s invocations=%.0f errors=%.0f stage=%d",
			pl.function, secOrNone(pl.first), secOrNone(pl.min), pl.read.Invocations, pl.read.Errors, st.Percent)
		x.measure(line)
		if !cumulative && !pl.decided && !bad && rp.Inconclusive() {
			why := "no metrics datapoints"
			if pl.read.Datapoints > 0 {
				why = fmt.Sprintf("%.0f of %.0f minimum invocations", pl.read.Invocations, rp.MinInvocations)
			}
			x.warn(fmt.Sprintf("%s: inconclusive: %s after the %s hold; judged by the healthcheck only", pl.function, why, st.Hold))
		}
	}
	return failures(part, x.forEach(len(part), true, func(i int) error {
		p, b, _, err := x.splits(part[i])
		if err != nil {
			return err
		}
		var w *alias.WindowRead
		if pl := byKey[part[i]]; cumulative && pl != nil {
			r := pl.read
			r.Cumulative, r.Min = true, rp.MinInvocations
			w = &r
		} else if pl != nil && (pl.decided || (!rp.Inconclusive() && !bad)) {
			r := pl.read
			if !pl.decided {
				r.Min = rp.MinInvocations // strict: not enough data fails closed
			}
			w = &r
		}
		if err := x.rollbackIfMoved(part[i], p, b, x.kit.Alias.ValidateStageFromWindow(x.stageCtx(part[i]), p, b, w)); err != nil {
			x.noteFailedOf(part[i])
			return err
		}
		return nil
	}))
}

func secOrNone(n int) string {
	if n < 0 {
		return "none"
	}
	return fmt.Sprint(n)
}

// cumulativeSince is where the cumulative reads of a progressive plan start: the move of the first stage. The first stage
// takes it from its hold start; a resumed run takes the earliest CONFIRMED move to the first stage's percentage from the
// ledger (CloudWatch holds the counters, so the reads are the ones the dead run would have made), or the hold start when
// the ledger has no time.
func (x *executor) cumulativeSince(rp *strategy.Plan, part []string, began time.Time) time.Time {
	if !x.planSince.IsZero() {
		return x.planSince
	}
	x.planSince = began
	if t, ok := x.firstMove(part, rp.Stages[0].Percent); ok && t.Before(began) {
		x.planSince = t
	}
	return x.planSince
}
