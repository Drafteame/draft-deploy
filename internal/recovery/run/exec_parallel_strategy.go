package run

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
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
	x.r.prog.line("%s", rolloutLine(&p))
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
		if f := x.stageHold(lanes, rp, st, part, false); len(f) > 0 {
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
	if rp.Strict {
		// A strict plan does not promote a function that had traffic before the deploy on the healthcheck alone: its new version must
		// show data. ONE hold after the 100% does both jobs: the bake (rp.Bake, when the plan has one) or, without a bake, the data grace
		// (at most StrictDataGrace, only when a function has not shown data yet and ending as soon as it does). Both read cumulatively
		// since the first stage's move and fail closed at their cap. The check leaves a trace whether it waited or not (final_check).
		before := x.dataSeenNow()
		var waited time.Duration
		var f []laneFailure
		switch {
		case rp.Bake > 0:
			t0 := x.r.clk.Now()
			f = x.stageHold(lanes, rp, strategy.Stage{Percent: 100, Hold: rp.Bake, Window: true}, x.stagedKeys(lanes), true)
			waited = max(x.r.clk.Now().Sub(t0), 0)
		case x.needsDataGrace(lanes, rp):
			t0 := x.r.clk.Now()
			f = x.stageHold(lanes, rp, strategy.Stage{Percent: 100, Hold: strategy.StrictDataGrace, Window: true, UntilData: true}, x.stagedKeys(lanes), true)
			waited = max(x.r.clk.Now().Sub(t0), 0)
		}
		x.finalCheck(lanes, rp, before, waited)
		return f
	}
	if rp.Bake > 0 {
		// The bake polls like a hold, cumulatively since the first stage's move: a datapoint that CloudWatch has not published yet
		// is not a verdict while hold remains.
		return x.stageHold(lanes, rp, strategy.Stage{Percent: 100, Hold: rp.Bake, Window: true}, x.stagedKeys(lanes), true)
	}
	return nil
}

// dataSeenNow is a copy of which functions have shown a datapoint of their new version so far.
func (x *executor) dataSeenNow() map[string]bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make(map[string]bool, len(x.dataSeen))
	for k, v := range x.dataSeen {
		out[k] = v
	}
	return out
}

// finalCheck records, for each function judged by metrics, what the check after the 100% of a strict plan found: data_present
// (it had data before the grace, which therefore did not wait for it), waited_<n>s (the data arrived during the grace) or
// no_data (the grace ran out: the VALIDATE_STAGE row fails it). It is an event of the rollout and a line of the report, always.
func (x *executor) finalCheck(lanes []*laneSteps, rp *strategy.Plan, before map[string]bool, waited time.Duration) {
	now := x.dataSeenNow()
	for _, k := range x.stagedKeys(lanes) {
		if rp.Judge[k] != strategy.JudgeMetrics {
			continue
		}
		p, _, _, err := x.splits(k)
		if err != nil {
			continue
		}
		info := telemetry.FinalCheckInfo{Function: p.Function, Decision: "data_present"}
		switch {
		case before[k]:
		case now[k]:
			info.Decision, info.GraceWaitedMS = fmt.Sprintf("waited_%ds", int(waited.Round(time.Second)/time.Second)), waited.Milliseconds()
		default:
			info.Decision, info.GraceWaitedMS = "no_data", waited.Milliseconds()
		}
		telemetry.Event(x.ctx, telemetry.EventFinalCheck, info)
		x.measure(fmt.Sprintf("final-check function=%s decision=%s graceWaitedMs=%d", p.Function, info.Decision, info.GraceWaitedMS))
	}
}

// needsDataGrace is true when a function judged by metrics (it had traffic before the deploy) has not shown a datapoint of its new
// version in any read so far.
func (x *executor) needsDataGrace(lanes []*laneSteps, rp *strategy.Plan) bool {
	keys := x.stagedKeys(lanes)
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, k := range keys {
		if rp.Judge[k] == strategy.JudgeMetrics && !x.dataSeen[k] {
			return true
		}
	}
	return false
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
func (x *executor) sharedWindow(lanes []*laneSteps, rp *strategy.Plan, stage telemetry.StageInfo, hold time.Duration, window bool, part []string) []laneFailure {
	if part == nil {
		part = x.stagedKeys(lanes)
	}
	began := x.r.clk.Now()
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
		// The watch reads what the new versions did since it began (the buckets of the minute it began in included), partial
		// buckets too and with no metrics delay: a window that ends `delay` ago with a period longer than the window
		// would miss the datapoints Lambda has not published yet.
		got, err := x.kit.Alias.ReadCumulative(x.ctx, x.r.in.Alias, qs, began, x.r.clk.Now(), time.Time{})
		if err != nil {
			err = &alias.ValidationError{Function: "service", Reason: "CloudWatch cannot be read; real traffic is not approved blind", Kind: alias.ValidationCloudWatch, Cause: err}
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
			// Strict stages keep failing closed without data (the watch is the cap); relaxed ones decide by the healthcheck.
			r.Min, r.Final = rp.MinInvocations, rp.Strict
			if !rp.Strict && b.Traffic != telemetry.TrafficLow && r.Datapoints == 0 {
				x.warn(fmt.Sprintf("function %s: no invocation datapoint of the new version after the %s watch (CloudWatch may not have ingested it yet): decided by the healthcheck", p.Function, hold))
			}
			w = &r
		}
		if err := x.rollbackIfMoved(part[i], p, b, x.inStage(x.stageCtx(part[i]), withFunction(stage, p.Function), func(c context.Context) error { return x.kit.Alias.ValidateStageFromWindow(c, p, b, w) })); err != nil {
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
	// first and min are the seconds since the alias move at the poll that first saw a datapoint, and the minimum of
	// invocations; -1 while not seen.
	first, min int
}

// stageHold is the hold of ONE stage for the whole service. It dwells its whole hold (st.Hold) and judges CUMULATIVELY:
// every plan.PollInterval it reads, with ONE batched GetMetricData, the new version and the old one of every function (low
// traffic ones too, for "any error") from the first stage's move, and the error rate is judged over the complete buckets
// once they hold plan.MinInvocations invocations; a bad read ends the hold at once. At the cap, a function that has not
// accumulated enough data fails closed in a strict stage and, in dev and feature, is judged by the pings only. The pings of
// the new versions keep running by qualifier during the hold. The FIRST stage also outlasts its hold until every function
// judged by metrics has shown its first datapoint, at most strategy.FirstDatapointMaxWait after its move (the poll that
// first sees the data is judged before the stage can end). Then ONE VALIDATE_STAGE row per function.
//
// The bake (bake true) is the same hold at 100 percent: it polls cumulatively since the first stage's move, so a datapoint that
// CloudWatch publishes late is waited for while hold remains. At the cap, a function with traffic that has still shown no
// datapoint fails (strict rule), and the measurement line carries the old version's invocations over the same range.
func (x *executor) stageHold(lanes []*laneSteps, rp *strategy.Plan, st strategy.Stage, part []string, bake bool) []laneFailure {
	began := x.holdStart(part, st.Percent)
	stage := telemetry.StageInfo{Percent: int64(st.Percent), Bake: bake, Start: began} // the span covers the hold, from the move to the decision
	spent := max(x.r.clk.Now().Sub(began), 0)
	if !st.Window || x.kit.Alias == nil {
		return x.sharedWindow(lanes, rp, stage, max(st.Hold-spent, 0), false, part)
	}
	var ps []*polled
	byKey := map[string]*polled{}
	for _, k := range part {
		p, _, _, err := x.splits(k)
		if err != nil {
			return []laneFailure{{key: k, err: err}}
		}
		pl := &polled{key: k, function: p.Function, first: -1, min: -1}
		ps, byKey[k] = append(ps, pl), pl
	}
	since := x.cumulativeSince(rp, part, began)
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
	awaitFirst := len(rp.Stages) > 0 && st.Percent == rp.Stages[0].Percent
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
	done := false // UntilData: every function judged by metrics has shown its data
	for elapsed, lastPing, last := spent, spent, spent == 0; (elapsed < end() || !last) && !bad && !done; last = true {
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
		open := ps // every function is read at every poll: the counters only grow and a later stage can still fail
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
			// Blue is the old version over the same range, in the same batched call.
			qs[i] = alias.WindowQuery{Function: pl.function, Version: p.Version, Blue: b.BlueVersion}
		}
		now := x.r.clk.Now()
		var through time.Time // strict: only the buckets that are complete by the ingestion latency count for the rate
		if rp.Strict {
			through = now.Add(-strategy.IngestionBucketCompleteP95)
		}
		got, err := x.kit.Alias.ReadCumulative(x.ctx, x.r.in.Alias, qs, since, now, through)
		if err != nil {
			// One failed poll is not a verdict: the next one reads the same cumulative range. What cannot be read by the
			// cap is judged like no data.
			continue
		}
		reads++
		sec := int(now.Sub(since).Round(time.Second) / time.Second)
		for _, pl := range open {
			pl.read = got[pl.function]
			if pl.first < 0 && (pl.read.Datapoints > 0 || pl.read.Invocations > 0) {
				pl.first = sec
			}
			if pl.read.Datapoints > 0 || pl.read.Invocations > 0 {
				x.mu.Lock()
				x.dataSeen[pl.key] = true
				x.mu.Unlock()
			}
			pl.read.Min = rp.MinInvocations
			if pl.read.Judgeable() && pl.min < 0 {
				pl.min = sec
			}
			if pl.read.Failing(rp.Judge[pl.key] != strategy.JudgeMetrics, rp.ErrorThreshold) {
				bad = true
			}
		}
		if st.UntilData {
			done = true
			for _, pl := range ps {
				if rp.Judge[pl.key] == strategy.JudgeMetrics && pl.read.Datapoints == 0 && pl.read.Invocations == 0 {
					done = false
				}
			}
		}
	}
	if x.kit.Stopper.Stopped() {
		return nil
	}
	if reads == 0 && len(ps) > 0 && (rp.Strict || bake) {
		err := &alias.ValidationError{Function: "service", Reason: "CloudWatch cannot be read; real traffic is not approved blind", Kind: alias.ValidationCloudWatch}
		x.kit.Stopper.Set(err)
		return []laneFailure{{key: "", err: err}}
	}
	for _, pl := range ps {
		line := fmt.Sprintf("stage-metrics function=%s firstDatapointAfterSec=%s minInvocationsAfterSec=%s invocations=%.0f errors=%.0f stage=%d",
			pl.function, secOrNone(pl.first), secOrNone(pl.min), pl.read.Invocations, pl.read.Errors, st.Percent)
		if bake { // what the old version did in the same range, to read a verdict at the cap
			line += fmt.Sprintf(" bake=true blueInvocations=%.0f", pl.read.BlueInvocations)
		}
		x.measure(line)
	}
	return failures(part, x.forEach(len(part), true, func(i int) error {
		p, b, _, err := x.splits(part[i])
		if err != nil {
			return err
		}
		var w *alias.WindowRead
		if pl := byKey[part[i]]; pl != nil {
			r := pl.read
			r.Cumulative, r.Min, r.Final = true, rp.MinInvocations, bake
			r.Hold, r.Grace = st.Hold, st.UntilData
			w = &r
		}
		if err := x.rollbackIfMoved(part[i], p, b, x.inStage(x.stageCtx(part[i]), withFunction(stage, p.Function), func(c context.Context) error { return x.kit.Alias.ValidateStageFromWindow(c, p, b, w) })); err != nil {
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

// validateAt validates one stage of the rollout of p's function: deploy.stage with its traffic percent.
func (x *executor) validateAt(p alias.Params, b alias.Baseline, percent int64, bake bool, wait time.Duration) error {
	return x.inStage(x.ctx, telemetry.StageInfo{Percent: percent, Bake: bake, Function: p.Function}, func(c context.Context) error {
		return x.kit.Alias.ValidateStage(c, p, b, wait)
	})
}

// inStage runs f inside the deploy.stage span described by si.
func (x *executor) inStage(ctx context.Context, si telemetry.StageInfo, f func(context.Context) error) error {
	sctx, end := telemetry.StartStage(ctx, si)
	err := f(sctx)
	end(err)
	return err
}

func withFunction(si telemetry.StageInfo, fn string) telemetry.StageInfo {
	si.Function = fn
	return si
}

// rolloutLine is the "Rollout:" line of the strategy that runs, written once the traffic of every function is known: the
// configured strategy can differ from it (a gradual one with no function with traffic goes direct in dev and feature).
func rolloutLine(p *strategy.Plan) string {
	if p.Degraded {
		return fmt.Sprintf("Rollout: strategy=%s (configured %s: %s)", p.Strategy, p.Requested, p.Reason)
	}
	if p.Strategy == config.StrategyDirect {
		if p.Watch == 0 {
			return "Rollout: strategy=direct (no watch)"
		}
		return fmt.Sprintf("Rollout: strategy=direct watch=%s", p.Watch)
	}
	steps := make([]int, len(p.Stages))
	for i, st := range p.Stages {
		steps[i] = st.Percent
	}
	return fmt.Sprintf("Rollout: strategy=%s steps=%v bake=%s (%d judged by metrics, %d by healthcheck only)",
		p.Strategy, steps, p.Bake, len(p.Judge)-len(p.LowTraffic), len(p.LowTraffic))
}
