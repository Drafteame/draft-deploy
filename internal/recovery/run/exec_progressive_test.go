package run

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit/sim"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// The progressive plan of prod (gradual with the stage defaults: 5, 20, 50, 75 and 100 percent, a 45 s hold per stage, polled
// every 15 s). It judges CUMULATIVELY: the new version is read from the first stage's move in every stage, every stage dwells its
// whole hold, an error before the rate can be judged fails, the rate is judged once complete buckets hold the minimum
// invocations, and having no data is not a failure.

// progService is a prod service of n functions on the progressive plan, with the timed CloudWatch of pollService.
func progService(t *testing.T, n int, series func(e *env, key string) fnSeries) (*env, Input, *cwTimed, Deps) {
	t.Helper()
	e, in, cw, d := pollService(t, n, "prod", series)
	noBake := 0 // the plan without its default bake: these tests are about the stages and the data grace
	r, err := strategy.Resolve("prod", nil, strategy.Flags{BakeSeconds: &noBake})
	if err != nil {
		t.Fatal(err)
	}
	if r.Strategy != "gradual" || len(r.Steps) != 4 || r.Step != 45*time.Second {
		t.Fatalf("the prod default is %+v", r)
	}
	in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyGradual, r.Policy()
	return e, in, cw, d
}

func stageValidations(rows []model.Step) (moves, stages int) {
	for _, r := range rows {
		switch r.Kind {
		case model.StepUpdateAlias:
			moves++
		case model.StepValidateStage:
			stages++
		}
	}
	return
}

// 5 stages, every one dwells its 45 s hold (three 15 s polls, no early end), one batched read per poll for the whole
// service, and a stage row per function per stage.
func TestProgressivePlanDwellsEveryStage(t *testing.T) {
	e, in, cw, d := progService(t, 2, healthy(15*time.Second))
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	if n := countSleeps(e, 15*time.Second); n != 12 {
		t.Fatalf("%d sleeps of the poll, want 12 (4 stages x 3 polls of a 45 s hold)", n)
	}
	if cw.polls() != 12 {
		t.Fatalf("%d GetMetricData calls, want 12 (one per poll for the whole service)", cw.polls())
	}
	for _, q := range cw.perPoll {
		if q != 8 {
			t.Fatalf("queries per poll = %v, want 8 (Errors and Invocations of the new and of the old version, per function)", cw.perPoll)
		}
	}
	rows := e.steps(t, rep.OperationID)
	requireAllConfirmed(t, rows)
	if moves, stages := stageValidations(rows); moves != 2*5 || stages != 2*4 {
		t.Fatalf("%d alias moves and %d stage rows, want 10 (5 per function) and 8 (4 per function)", moves, stages)
	}
	// Cumulative: every read starts at the move of the first stage.
	for _, s := range cw.starts {
		if !s.Equal(cw.starts[0]) {
			t.Fatalf("reads start at %v, want all at the first move %v", cw.starts, cw.starts[0])
		}
	}
	if len(rep.Warnings) != 0 {
		t.Fatalf("warnings %v", rep.Warnings)
	}
}

// An error of the new version in the first stage (5%): before the rate can be judged any error fails. The hold ends at the
// poll that sees it, everything goes back, and no later stage is moved.
func TestProgressiveErrorInTheFirstStageRollsBack(t *testing.T) {
	e, in, cw, d := progService(t, 2, func(_ *env, k string) fnSeries {
		if k == "f01" {
			return fnSeries{arrive: 15 * time.Second, inv: 10, errs: 1}
		}
		return fnSeries{arrive: 15 * time.Second, inv: 1000}
	})
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "1")
	if cw.polls() != 1 {
		t.Fatalf("%d polls, want 1 (the first stage ended at the first poll that saw the error)", cw.polls())
	}
	if !strings.Contains(err.Error(), "errors before its error rate could be judged") {
		t.Fatalf("err = %v", err)
	}
	if moves, _ := stageValidations(e.steps(t, rep.OperationID)); moves < 2 {
		t.Fatalf("moves %d", moves)
	}
	requireQuiet(t, e.steps(t, rep.OperationID))
}

// DEV-1019: in prod a function that had traffic before the deploy and shows no datapoint of the new version, even after the
// StrictDataGrace, fails closed: rolled_back.no_data.
func TestProgressiveNoDataWithTrafficBaselineRollsBack(t *testing.T) {
	e, in, _, d := progService(t, 2, healthy(-1))
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	if !strings.Contains(err.Error(), "no invocation datapoints") {
		t.Fatalf("err = %v", err)
	}
	e.requireAliasesOn(t, 2, "1")
}

// cwStamped answers GetMetricData with 1-minute buckets and their timestamps, counted from the minute of the first read: the
// invocations and errors of each bucket per function come from series(fn, bucketIndex).
type cwStamped struct {
	cwBatch
	series func(fn, version string, bucket int) (inv, errs float64)
	mu2    sync.Mutex
	base   time.Time
}

func (m *cwStamped) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	m.mu2.Lock()
	if m.base.IsZero() {
		m.base = aws.ToTime(in.StartTime)
	}
	base := m.base
	m.mu2.Unlock()
	out := &cloudwatch.GetMetricDataOutput{}
	for _, q := range in.MetricDataQueries {
		fn, ver := "", ""
		for _, d := range q.MetricStat.Metric.Dimensions {
			switch aws.ToString(d.Name) {
			case "FunctionName":
				fn = aws.ToString(d.Value)
			case "ExecutedVersion":
				ver = aws.ToString(d.Value)
			}
		}
		r := cwtypes.MetricDataResult{Id: q.Id}
		for ts := aws.ToTime(in.StartTime); ts.Before(aws.ToTime(in.EndTime)); ts = ts.Add(time.Minute) {
			inv, errs := m.series(fn, ver, int(ts.Sub(base)/time.Minute))
			v := inv
			if aws.ToString(q.MetricStat.Metric.MetricName) == "Errors" {
				v = errs
			}
			r.Values, r.Timestamps = append(r.Values, v), append(r.Timestamps, ts)
		}
		out.MetricDataResults = append(out.MetricDataResults, r)
	}
	return out, nil
}

func stampedService(t *testing.T, traffic func(string) bool, series func(fn, version string, bucket int) (float64, float64)) (*env, Input, Deps) {
	t.Helper()
	e, in, _, d := progService(t, 2, healthy(-1))
	cw := &cwStamped{series: series}
	cw.traffic, cw.baseline, cw.green = traffic, 6000, func(string) float64 { return 0 }
	d.Clients.Metrics = cw
	return e, in, d
}

// Cumulative judgment: the rate is judged once complete buckets hold the minimum (here the first minute: 100 invocations),
// across the stages. One error in 300 invocations is within the threshold (0.75%) and the deploy goes on; the same error
// with the rate of a burst (10 in the last minute) rolls back.
func TestProgressiveErrorRateIsCumulativeAcrossStages(t *testing.T) {
	all := func(string) bool { return true }
	t.Run("an error within the threshold passes once the rate can be judged", func(t *testing.T) {
		e, in, d := stampedService(t, all, func(_, ver string, b int) (float64, float64) {
			if b == 2 && ver == "2" {
				return 100, 1
			}
			return 100, 0
		})
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "2")
	})
	t.Run("a burst over the threshold rolls back", func(t *testing.T) {
		e, in, d := stampedService(t, all, func(_, ver string, b int) (float64, float64) {
			if b >= 2 && ver == "2" {
				return 100, 10
			}
			return 100, 0
		})
		rep, err := Deploy(t.Context(), d, in)
		if err == nil || rep.Result != string(model.OpRolledBack) || !strings.Contains(err.Error(), "error rate") {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "1")
	})
}

// A function below the feasible rate (low traffic) is judged by the healthcheck and any error of the new version.
func TestProgressiveLowTrafficFunctionFailsOnAnyError(t *testing.T) {
	onlyF00 := func(fn string) bool { return strings.HasSuffix(fn, "f00") }
	t.Run("clean", func(t *testing.T) {
		e, in, d := stampedService(t, onlyF00, func(string, string, int) (float64, float64) { return 100, 0 })
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "2")
	})
	t.Run("one error", func(t *testing.T) {
		e, in, d := stampedService(t, onlyF00, func(fn, _ string, _ int) (float64, float64) {
			if strings.HasSuffix(fn, "f01") {
				return 3, 1 // the low-traffic function: one error in a handful of invocations
			}
			return 100, 0
		})
		rep, err := Deploy(t.Context(), d, in)
		if err == nil || rep.Result != string(model.OpRolledBack) || !strings.Contains(err.Error(), "low traffic") {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "1")
	})
}

// Resume in the middle of the plan: the process dies at the first poll of the third stage (50%). Resume derives the stage from
// AWS, holds that stage and the next one, and reads the counters from the move of the FIRST stage (the ledger's CONFIRMED
// time), the same range the dead process was reading.
func TestProgressiveResumeMidPlanKeepsTheCumulativeRange(t *testing.T) {
	e, in, cw, d := progService(t, 2, healthy(15*time.Second))
	sleep := d.Sleep
	s := cutAtPoll(t, e, in, d, cw, 7)
	if _, w := e.aliasShape(t, "f00"); len(w) != 1 || w["1"] != 0.5 {
		t.Fatalf("the alias of f00 weighs %v, want 50 percent on the baseline", w)
	}
	before := cw.polls()
	rep, err := resumeKeepingSeries(t, e, in, d, sleep)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	requireQuiet(t, e.steps(t, s.r.opID))
	if got := cw.polls() - before; got != 4 {
		t.Fatalf("the resumed run polled %d times, want 4 (one read of the 50 percent stage, whose hold already passed while nobody held, then 3 polls of the 75 percent stage)", got)
	}
	// The earliest CONFIRMED move of the first stage (5 percent), floored to the minute, from the ledger.
	var firstMove int64
	for _, r := range e.steps(t, s.r.opID) {
		var d moveDesired
		if r.Kind == model.StepUpdateAlias && r.ConfirmedAt > 0 && json.Unmarshal([]byte(r.Desired), &d) == nil && d.GreenPercent == 5 &&
			(firstMove == 0 || r.ConfirmedAt < firstMove) {
			firstMove = r.ConfirmedAt
		}
	}
	want := time.UnixMilli(firstMove).UTC().Truncate(time.Minute)
	for _, st := range cw.starts[before:] {
		if !st.Equal(want) {
			t.Fatalf("the resumed read starts at %v, want the first stage's move %v (not the hold of the stage it resumed in)", st, want)
		}
	}
	if moves, stages := stageValidations(e.steps(t, s.r.opID)); moves != 2*5 || stages != 2*4 {
		t.Fatalf("%d alias moves and %d stage rows, want 10 and 8", moves, stages)
	}
}

// Call budget of the progressive plan: the extra Lambda calls per function against a direct deploy of the same service. Every
// stage after the first move is one more UpdateAlias (control plane) and one more GetFunction (its own bucket: the move's
// precondition read); the alias read is cached (no extra GetAlias), the healthchecks are Invoke (not Lambda control calls) and
// CloudWatch reads are not Lambda calls. So 4 more control calls per function than a direct deploy:
// the steady-state code-only profile (10 control calls per function direct, plus ListTags once per deploy) becomes 14, above the
// 14 budget (maxControlCallsPerFunction, raised from 12.6 for this plan; docs/recovery/RATE-LIMIT.md). GetFunction (own 100 req/s quota), GetPolicy (own 15 req/s)
// and Invoke are not control plane calls and never count against that budget.
func TestProgressiveCallProfile(t *testing.T) {
	count := func(e *env) map[string]int {
		got := map[string]int{}
		for _, m := range profileMethods {
			if c := e.lam.CallCount(m); c > 0 {
				got[m] = c
			}
		}
		return got
	}
	control := func(calls map[string]int) (n int) {
		for op, c := range calls {
			if ratelimit.ClassOf(op) == ratelimit.ClassControl {
				n += c
			}
		}
		return
	}
	const n = 3
	e, in, _, d := parService(t, n, n)
	if rep, err := Deploy(t.Context(), d, in); err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("direct: %v %+v", err, rep)
	}
	direct := count(e)
	pe, pin, _, pd := progService(t, n, healthy(15*time.Second))
	if rep, err := Deploy(t.Context(), pd, pin); err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("progressive: %v %+v", err, rep)
	}
	prog := count(pe)
	if got := control(prog) - control(direct); got != 4*n {
		t.Fatalf("%d extra control plane calls, want %d (4 per function)", got, 4*n)
	}
	// The fixture is not a code-only steady-state deploy, so the absolute numbers differ from the profile; the DIFFERENCE between
	// the plan and direct is what the rate limiter simulation assumes (sim.MeasuredProfile): control plane per function 10 -> 14
	// (GetFunction, GetPolicy and Invoke have their own quotas and are excluded), GetFunction 13 -> 17.
	sd, sp := sim.MeasuredProfile(sim.Direct), sim.MeasuredProfile(sim.Progressive)
	if sim.ControlCalls(sp)-sim.ControlCalls(sd) != 4 || sp["GetFunction"]-sd["GetFunction"] != 4 || sim.ControlCalls(sp) != 14 {
		t.Fatalf("sim profiles: direct %v, progressive %v", sd, sp)
	}
	// The budget is exactly what the progressive plan needs (5 UpdateAlias): lowering it breaks the prod default, raising it
	// without a reason loosens the other strategies.
	if float64(sim.ControlCalls(sp)) != maxControlCallsPerFunction {
		t.Fatalf("progressive plan needs %d control plane calls per function, the budget is %.1f", sim.ControlCalls(sp), maxControlCallsPerFunction)
	}
	t.Logf("direct %v (control %d, %.2f per function)", direct, control(direct), float64(control(direct))/n)
	t.Logf("progressive %v (control %d, %.2f per function)", prog, control(prog), float64(control(prog))/n)
	extra := map[string]int{}
	for op, c := range prog {
		if c != direct[op] {
			extra[op] = c - direct[op]
		}
	}
	wantExtra := map[string]int{"UpdateAlias": 4 * n, "GetFunction": 4 * n}
	if !maps.Equal(extra, wantExtra) {
		t.Fatalf("extra calls of the progressive plan over direct: %v, want %v (4 more moves per function, each with its GetFunction)", extra, wantExtra)
	}
}

// Dev and feature default: direct to 100%, then a 60 s watch with a healthcheck every 20 s of the NEW version (by qualifier),
// during the watch. Without a watch the same deploy has the final pings only.
func TestDirectWatchPingsEvery20Seconds(t *testing.T) {
	run := func(t *testing.T, flags strategy.Flags) (pings int, e *env) {
		e, in, _, d := parService(t, 2, 2)
		r, err := strategy.Resolve("dev", nil, flags)
		if err != nil {
			t.Fatal(err)
		}
		in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyDirect, r.Policy()
		var mu sync.Mutex
		e.lam.SetInvokeHandler(e.names["f00"], "2", func(string, []byte) (fakes.InvokeResult, error) {
			mu.Lock()
			pings++
			mu.Unlock()
			return fakes.InvokeResult{StatusCode: 200, Payload: []byte(`{}`)}, nil
		})
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		return pings, e
	}
	pings, e := run(t, strategy.Flags{})
	zero := 0
	base, _ := run(t, strategy.Flags{WatchSeconds: &zero})
	if n := countSleeps(e, 20*time.Second); n != 3 {
		t.Fatalf("%d sleeps of 20 s, want 3 (the 60 s watch in slices of the healthcheck interval)", n)
	}
	if pings-base != 3 {
		t.Fatalf("%d pings of the new version with the watch, %d without: want 3 more (at 20 s and 40 s, and the one of the window's validation)", pings, base)
	}
}

// DEV-1014 and DEV-917: a direct release in dev whose functions have no traffic has no watch: the final pings, 1 s apart,
// are the only waits, so the rollout waits 2 s and the release stays far under the minute of the acceptance target.
func TestDirectWithoutTrafficHasNoWatchAndWaitsUnderAMinute(t *testing.T) {
	e, in, _, d := parService(t, 3, 3)
	d.Clients.Metrics = &cwBatch{traffic: func(string) bool { return false }, green: func(string) float64 { return 0 }}
	r, err := strategy.Resolve("dev", nil, strategy.Flags{})
	if err != nil {
		t.Fatal(err)
	}
	in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyDirect, r.Policy()
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	var total time.Duration
	for _, s := range e.clk.slept() {
		total += s
	}
	if n := countSleeps(e, 20*time.Second); n != 0 {
		t.Fatalf("%d sleeps of 20 s: a direct release without traffic has no watch", n)
	}
	// The settle rounds are FinalPings-1 gaps of 1 s; VALIDATE_SERVICE of each of the 3 functions of parService
	// spaces its own 3 pings by 1 s too (2 gaps each, DEV-1062).
	if want := strategy.FinalPings - 1 + 3*2; countSleeps(e, time.Second) != want {
		t.Fatalf("%d gaps of 1 s between the pings, want %d", countSleeps(e, time.Second), want)
	}
	if total >= time.Minute {
		t.Fatalf("the release slept %s in all, want under a minute", total)
	}
}

// cwCum answers each poll (the k-th GetMetricData call, 1..12: three per stage) with CUMULATIVE totals of the new version and of
// the old one, as CloudWatch would from the move of the first stage.
type cwCum struct {
	cwBatch
	mu2   sync.Mutex
	k     int
	total func(k int, blue bool) (inv, errs float64)
}

func (m *cwCum) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	m.mu2.Lock()
	m.k++
	k := m.k
	m.mu2.Unlock()
	out := &cloudwatch.GetMetricDataOutput{}
	for _, q := range in.MetricDataQueries {
		blue := false
		for _, d := range q.MetricStat.Metric.Dimensions {
			blue = blue || (aws.ToString(d.Name) == "ExecutedVersion" && aws.ToString(d.Value) == "1")
		}
		inv, errs := m.total(k, blue)
		v := inv
		if aws.ToString(q.MetricStat.Metric.MetricName) == "Errors" {
			v = errs
		}
		r := cwtypes.MetricDataResult{Id: q.Id}
		if inv > 0 {
			r.Values = []float64{v}
		}
		out.MetricDataResults = append(out.MetricDataResults, r)
	}
	return out, nil
}

func cumService(t *testing.T, total func(k int, blue bool) (float64, float64)) (*env, Input, *cwCum, Deps) {
	t.Helper()
	e, in, _, d := progService(t, 2, healthy(-1))
	cw := &cwCum{total: total}
	cw.traffic, cw.baseline, cw.green = func(string) bool { return true }, 6000, func(string) float64 { return 0 }
	d.Clients.Metrics = cw
	return e, in, cw, d
}

// The comparison with the old version and the cumulative minimum, in the run. The new version has no data in the first two
// stages (judged as low traffic: nothing wrong), its cumulative invocations reach the minimum of 50 at the 7th poll (the first
// poll of the THIRD stage) and the rate is judged only then, over the sums.
func TestProgressiveRateIsJudgedWhenTheCumulativeReachesTheMinimum(t *testing.T) {
	// 7.2 invocations per poll from the 1st; the errors that make the rate come with the 7th poll (50.4 invocations)
	newV := func(k int, errs float64) (float64, float64) {
		e := 0.0
		if k >= 7 {
			e = errs
		}
		return 7.2 * float64(k), e
	}
	t.Run("new 1% and old 0% rolls back at the third stage, from the sums", func(t *testing.T) {
		// 1 error in 50.4 invocations is 2%: above the threshold, old has no errors
		e, in, cw, d := cumService(t, func(k int, blue bool) (float64, float64) {
			if blue {
				return 1000 * float64(k), 0
			}
			return newV(k, 1)
		})
		rep, err := Deploy(t.Context(), d, in)
		if err == nil || rep.Result != string(model.OpRolledBack) || !strings.Contains(err.Error(), "more than double") {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "1")
		if cw.k != 7 {
			t.Fatalf("decided at poll %d, want 7 (the cumulative reached 50 invocations at the third stage, not before)", cw.k)
		}
	})
	t.Run("new 2% and old 4% passes: over the threshold but not double the old one", func(t *testing.T) {
		e, in, _, d := cumService(t, func(k int, blue bool) (float64, float64) {
			if blue {
				return 1000 * float64(k), 40 * float64(k) // 4%
			}
			return newV(k, 1)
		})
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "2")
	})
	t.Run("the old version without data: the threshold alone judges", func(t *testing.T) {
		_, in, _, d := cumService(t, func(k int, blue bool) (float64, float64) {
			if blue {
				return 0, 0
			}
			return newV(k, 1)
		})
		rep, err := Deploy(t.Context(), d, in)
		if err == nil || rep.Result != string(model.OpRolledBack) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
	})
}
