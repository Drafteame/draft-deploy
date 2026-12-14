package run

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// cwBatch plays CloudWatch for the shared window: GetMetricStatistics answers the baseline of the blue version (traffic
// or not, by function), GetMetricData answers the window of the new version for ALL functions of the call, and both are
// counted.
type cwBatch struct {
	mu         sync.Mutex
	statCalls  int
	dataCalls  int
	dataQuerys []int
	// traffic says whether the blue version of a function (AWS name) has traffic.
	traffic func(fn string) bool
	// green is the errors out of 1000 invocations of the new version of a function (AWS name); the blue version has none.
	green func(fn string) float64
	// baseline is the invocations of the blue version over the lookback when it has traffic (1000 when zero).
	baseline float64
}

func (m *cwBatch) GetMetricStatistics(_ context.Context, in *cloudwatch.GetMetricStatisticsInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	m.mu.Lock()
	m.statCalls++
	m.mu.Unlock()
	fn := ""
	for _, d := range in.Dimensions {
		if aws.ToString(d.Name) == "FunctionName" {
			fn = aws.ToString(d.Value)
		}
	}
	out := &cloudwatch.GetMetricStatisticsOutput{}
	if aws.ToString(in.MetricName) == "Invocations" && m.traffic(fn) {
		sum := m.baseline
		if sum == 0 {
			sum = 1000
		}
		out.Datapoints = []cwtypes.Datapoint{{Sum: aws.Float64(sum)}}
	}
	return out, nil
}

func (m *cwBatch) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	m.mu.Lock()
	m.dataCalls++
	m.dataQuerys = append(m.dataQuerys, len(in.MetricDataQueries))
	m.mu.Unlock()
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
		v := 1000.0
		if aws.ToString(q.MetricStat.Metric.MetricName) == "Errors" {
			v = 0 // the blue version (1) has no errors
			if ver != "1" {
				v = m.green(fn)
			}
		}
		out.MetricDataResults = append(out.MetricDataResults, cwtypes.MetricDataResult{Id: q.Id, Values: []float64{v}})
	}
	return out, nil
}

// stratService is parService with a rollout of package strategy on a dev stage (a one-step gradual for "gradual": its hold is
// 45 s), polled every 15 s and pinged every 20 s, and a CloudWatch with the given traffic (its new version has data from the first poll).
func stratService(t *testing.T, n, c int, strat string, cw *cwBatch) (*env, Input, *pLambda, Deps) {
	t.Helper()
	e, in, pl, d := parService(t, n, c)
	d.Clients.Metrics = cw
	f := strategy.Flags{Strategy: strat}
	if strat == "gradual" {
		f.Steps = []int{10} // a one-step gradual
	}
	r, err := strategy.Resolve("dev", nil, f)
	if err != nil {
		t.Fatal(err)
	}
	r.PingInterval = 20 * time.Second
	in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategy(strat), r.Policy()
	return e, in, pl, d
}

func countSleeps(e *env, d time.Duration) int {
	n := 0
	for _, s := range e.clk.slept() {
		if s == d {
			n++
		}
	}
	return n
}

// One-step gradual, 4 functions: every alias moves to 10 percent together (B2), then ONE hold that dwells its 45 s (three
// 15 s polls) with ONE GetMetricData per poll for the whole service (the new and the old version: 16 queries), then the
// VALIDATE_STAGE rows, then everybody to 100.
func TestParallelOneStepHoldsOnceAndReadsMetricsOncePerPoll(t *testing.T) {
	cw := &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
	e, in, _, d := stratService(t, 4, 4, "gradual", cw)
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 4, "2")
	if cw.dataCalls != 3 || cw.dataQuerys[0] != 16 || cw.dataQuerys[1] != 16 || cw.dataQuerys[2] != 16 {
		t.Fatalf("GetMetricData calls = %d %v, want one per poll (3) with 16 queries", cw.dataCalls, cw.dataQuerys)
	}
	if n := countSleeps(e, 15*time.Second); n != 3 {
		t.Fatalf("%d sleeps of the poll, want 3 (the stage dwells its whole hold)", n)
	}
	rows := e.steps(t, rep.OperationID)
	requireAllConfirmed(t, rows)
	// Order of the barrier: 4 moves to 10, 4 stage rows, 4 moves to 100.
	var seq []string
	for _, r := range rows {
		switch r.Kind {
		case model.StepUpdateAlias:
			seq = append(seq, "A")
		case model.StepValidateStage:
			seq = append(seq, "S")
		}
	}
	if got := strings.Join(seq, ""); got != "AAAASSSSAAAA" {
		t.Fatalf("alias/stage rows = %s, want AAAASSSSAAAA", got)
	}
}

// A function with errors above the threshold fails the whole service: every alias is restored, the operation ends
// ROLLED_BACK (aliases had moved), nothing is left open, and the hold ended at the first poll that saw the bad rate.
func TestParallelOneStepOneBadFunctionRestoresAll(t *testing.T) {
	cw := &cwBatch{traffic: func(string) bool { return true }}
	e, in, _, d := stratService(t, 4, 4, "gradual", cw)
	bad := e.names["f02"]
	cw.green = func(fn string) float64 {
		if fn == bad {
			return 500
		}
		return 0
	}
	before := e.cbvState(t)
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 4, "1")
	requireQuiet(t, e.steps(t, rep.OperationID))
	requireFree(t, e.cbvState(t), before.generation+1)
	if cw.dataCalls != 1 {
		t.Fatalf("%d GetMetricData calls, want 1 (a bad read ends the hold at once)", cw.dataCalls)
	}
}

// Low traffic: every function low degrades to direct (warning with the reason, no window, no hold); with ONE function
// low the others are judged by metrics and the low one rides along, judged by the healthcheck only.
func TestParallelOneStepLowTrafficDegradesOrRidesAlong(t *testing.T) {
	t.Run("every function low: direct", func(t *testing.T) {
		cw := &cwBatch{traffic: func(string) bool { return false }, green: func(string) float64 { return 0 }}
		e, in, _, d := stratService(t, 3, 3, "gradual", cw)
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 3, "2")
		if cw.dataCalls != 0 || countSleeps(e, 15*time.Second) != 0 {
			t.Fatalf("a degraded plan held or read a window: %d reads, %d hold sleeps", cw.dataCalls, countSleeps(e, 15*time.Second))
		}
		if !strings.Contains(strings.Join(rep.Warnings, "|"), "degraded to direct") {
			t.Fatalf("warnings = %v", rep.Warnings)
		}
		for _, r := range e.steps(t, rep.OperationID) {
			if r.Kind == model.StepValidateStage {
				t.Fatalf("a direct run wrote a VALIDATE_STAGE row: %+v", r)
			}
		}
	})
	t.Run("one function low: judged by the healthcheck", func(t *testing.T) {
		cw := &cwBatch{green: func(string) float64 { return 0 }}
		e, in, _, d := stratService(t, 3, 3, "gradual", cw)
		low := e.names["f01"]
		cw.traffic = func(fn string) bool { return fn != low }
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		if cw.dataCalls != 3 || cw.dataQuerys[0] != 12 {
			t.Fatalf("GetMetricData = %d %v, want one call per poll with the 12 queries of the 3 functions (a low traffic one is read too, for any error)", cw.dataCalls, cw.dataQuerys)
		}
		stages := 0
		for _, r := range e.steps(t, rep.OperationID) {
			if r.Kind == model.StepValidateStage {
				stages++
			}
		}
		if stages != 3 {
			t.Fatalf("%d VALIDATE_STAGE rows, want one per function (3)", stages)
		}
	})
}

// 50 functions, pool of 10: still ONE hold and ONE GetMetricData per poll; the moves go in waves of ten.
func TestParallelOneStep50FunctionsStillOneHold(t *testing.T) {
	cw := &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
	e, in, pl, d := stratService(t, 50, 10, "gradual", cw)
	move := &groupBarrier{size: 10}
	pl.hook = func(m, _ string) error {
		if m == "UpdateAlias" {
			return move.wait()
		}
		return nil
	}
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 50, "2")
	if cw.dataCalls != 3 || cw.dataQuerys[0] != 200 {
		t.Fatalf("GetMetricData = %d %v", cw.dataCalls, cw.dataQuerys)
	}
	if n := countSleeps(e, 15*time.Second); n != 3 {
		t.Fatalf("%d hold sleeps with 50 functions, want 3", n)
	}
	if p := pl.peak.Load(); p > 10 {
		t.Fatalf("peak %d", p)
	}
}

// A process that dies during the hold leaves no open step and every alias at the stage percentage; resume re-derives the
// state from the ledger and AWS and brings the service to the end.
func TestParallelOneStepCutDuringTheHoldLeavesAQuietLedger(t *testing.T) {
	cw := &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
	e, in, _, d := stratService(t, 3, 3, "gradual", cw)
	type cut struct{}
	var once sync.Once
	sleep := d.Sleep
	d.Sleep = func(ctx context.Context, dur time.Duration) error {
		if dur == 15*time.Second {
			once.Do(func() { panic(cut{}) })
		}
		return sleep(ctx, dur)
	}
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatal(err)
	}
	died := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(cut); !ok {
					panic(r)
				}
				died = true
			}
		}()
		_, _ = s.Execute()
	}()
	if !died {
		t.Fatal("the process did not die in the hold")
	}
	e.die(s)
	rows := e.steps(t, s.r.opID)
	requireQuiet(t, rows)
	requireAllConfirmed(t, rows)
	for i := range 3 {
		out, gerr := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names[fmt.Sprintf("f%02d", i)]), Name: aws.String("live")})
		if gerr != nil || aws.ToString(out.FunctionVersion) != "2" || out.RoutingConfig == nil || out.RoutingConfig.AdditionalVersionWeights["1"] != 0.9 {
			t.Fatalf("alias f%02d = %v %s %v, want 10 percent on 2 (blue 1 at 0.9)", i, gerr, aws.ToString(out.FunctionVersion), out.RoutingConfig)
		}
	}
	// Resume re-derives from the ledger and AWS (nothing durable records the barrier) and finishes the rollout.
	d.Sleep = sleep
	rin, _ := e.resumeInput(t, in.PackageHash)
	rin.Input.Strategy, rin.Input.Rollout, rin.Input.Resolved, rin.Input.Concurrency = in.Strategy, in.Rollout, in.Resolved, in.Concurrency
	rep, rerr := Resume(t.Context(), d, rin)
	if rerr != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", rerr, rep)
	}
	e.requireAliasesOn(t, 3, "2")
	requireQuiet(t, e.steps(t, s.r.opID))
}

// Direct takes the rounds and the spacing of the final pings from the plan, not from constants.
func TestParallelDirectFinalPingsComeFromThePlan(t *testing.T) {
	cw := &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
	e, in, _, d := stratService(t, 3, 3, "direct", cw)
	in.Resolved.PingSpacing = 5 * time.Second
	in.Resolved.Watch = 0
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	if n, old := countSleeps(e, 5*time.Second), countSleeps(e, settleGap); n != strategy.FinalPings-1 || old != 0 {
		t.Fatalf("%d gaps of 5 s and %d of the old 3 s, want %d and 0", n, old, strategy.FinalPings-1)
	}
	if cw.dataCalls != 0 {
		t.Fatal("direct read a window")
	}
}

// A blue version with 100 invocations in the lookback (above minInvocations, 0.33 rps) enters the rollout on dev and feature
// (the rps_95 rule applies to strict stages only) and is low traffic on prod, where the reference stage (10 percent, 120 s cap) needs
// 3331 (about 11.1 rps). Low traffic on prod keeps the staged plan (a strict stage never degrades to direct), judged by the healthcheck and any
// error read from CloudWatch, so its stages read metrics but it has no bake; on dev it degrades to direct. On prod 6000 (20 rps) enters the rollout with a window.
func TestClassificationRuleByStage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stage    string
		baseline float64
		staged   bool // the stages read CloudWatch
		degraded bool // degrades to direct (dev and feature only)
	}{
		{"dev 100", "dev", 100, true, false},
		{"feature 100", "feature", 100, true, false},
		{"dev 10", "dev", 10, false, true},
		{"prod 100", "prod", 100, true, false},
		{"prod 3.3 rps", "prod", 1000, true, false},
		{"prod 20 rps", "prod", 6000, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cw := &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }, baseline: tc.baseline}
			e, in, _, d := parService(t, 2, 2)
			d.Clients.Metrics = cw
			r, err := strategy.Resolve(tc.stage, nil, strategy.Flags{Strategy: "gradual", Steps: []int{10}})
			if err != nil {
				t.Fatal(err)
			}
			in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyGradual, r.Policy()
			rep, err := Deploy(t.Context(), d, in)
			if err != nil || rep.Result != string(model.OpSucceeded) {
				t.Fatalf("Deploy: %v %+v", err, rep)
			}
			e.requireAliasesOn(t, 2, "2")
			degraded := false
			for _, w := range rep.Warnings {
				degraded = degraded || strings.Contains(w, "degraded to direct")
			}
			if degraded != tc.degraded || (cw.dataCalls > 0) != tc.staged {
				t.Fatalf("degraded=%v metric reads=%d warnings=%v, want degraded %v staged %v", degraded, cw.dataCalls, rep.Warnings, tc.degraded, tc.staged)
			}
		})
	}
}

// Prod never degrades to direct: with every function low traffic the full plan (5, 20, 50, 75) runs, every stage reads the
// errors of the new version (the same batched GetMetricData, every poll) and ANY error of a function judged by the healthcheck
// rolls the release back, with no comparison against the old version's rate. One error in 1000 invocations, first seen in the
// 20 percent stage, restores every alias.
func TestStrictStageLowTrafficAnyErrorInAStageRollsBack(t *testing.T) {
	cw := &cwBatch{traffic: func(string) bool { return false }}
	e, in, _, d := parService(t, 3, 3)
	d.Clients.Metrics = cw
	r, err := strategy.Resolve("prod", nil, strategy.Flags{})
	if err != nil {
		t.Fatal(err)
	}
	in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyGradual, r.Policy()
	bad := e.names["f01"]
	polls := int(r.Step / r.PollInterval) // polls of one stage hold: the 20 percent stage starts at the next one
	cw.green = func(fn string) float64 {
		cw.mu.Lock()
		n := cw.dataCalls
		cw.mu.Unlock()
		if fn == bad && n > polls {
			return 1
		}
		return 0
	}
	before := e.cbvState(t)
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	if strings.Contains(strings.Join(rep.Warnings, "|"), "degraded to direct") {
		t.Fatalf("a strict stage degraded to direct: %v", rep.Warnings)
	}
	e.requireAliasesOn(t, 3, "1")
	requireQuiet(t, e.steps(t, rep.OperationID))
	requireFree(t, e.cbvState(t), before.generation+1)
	if cw.dataCalls != polls+1 {
		t.Fatalf("%d GetMetricData calls, want %d: every poll of the 5 percent stage read the errors, and the first poll of the 20 percent stage saw the error and ended the hold", cw.dataCalls, polls+1)
	}
}
