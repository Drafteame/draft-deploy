package run

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// fnSeries is what CloudWatch shows for the NEW version of one function: nothing until `arrive` after the alias move
// (the ingestion latency), then `inv` invocations and `errs` errors.
type fnSeries struct {
	arrive    time.Duration // never when negative
	inv, errs float64
}

// cwTimed is a CloudWatch with latency: GetMetricData answers by the time elapsed since the hold started, counted in polls of
// 15 s (the virtual clock is shared with the lease renewer, which advances it too, so it is not a measure of the hold).
type cwTimed struct {
	cwBatch
	clk    *vclock
	series func(fn string) fnSeries

	mu2      sync.Mutex
	polled   int
	holdOpen bool
	// perPoll is the number of queries of each GetMetricData call.
	perPoll []int
	// starts are the StartTime of every GetMetricData call.
	starts []time.Time
}

// moved says an alias moved: the next 15 s sleep is the start of a hold, and its start is "the alias move" of the series.
func (m *cwTimed) moved() { m.mu2.Lock(); m.holdOpen = false; m.mu2.Unlock() }

func (m *cwTimed) sleeping(d time.Duration) {
	if d != 15*time.Second {
		return
	}
	m.mu2.Lock()
	if !m.holdOpen {
		m.holdOpen, m.polled = true, 0
	}
	m.mu2.Unlock()
}

func (m *cwTimed) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	m.mu2.Lock()
	m.polled++
	elapsed := time.Duration(m.polled) * 15 * time.Second
	m.perPoll = append(m.perPoll, len(in.MetricDataQueries))
	m.starts = append(m.starts, aws.ToTime(in.StartTime))
	m.mu2.Unlock()
	out := &cloudwatch.GetMetricDataOutput{}
	for _, q := range in.MetricDataQueries {
		fn := ""
		for _, d := range q.MetricStat.Metric.Dimensions {
			if aws.ToString(d.Name) == "FunctionName" {
				fn = aws.ToString(d.Value)
			}
		}
		s := m.series(fn)
		r := cwtypes.MetricDataResult{Id: q.Id}
		if s.arrive >= 0 && elapsed >= s.arrive {
			v := s.inv
			if aws.ToString(q.MetricStat.Metric.MetricName) == "Errors" {
				v = s.errs
			}
			r.Values = []float64{v}
		}
		out.MetricDataResults = append(out.MetricDataResults, r)
	}
	return out, nil
}

func (m *cwTimed) polls() int { m.mu2.Lock(); defer m.mu2.Unlock(); return len(m.perPoll) }

// pollService is a canary service of n functions on the given stage: cap = the stage's canary hold, polled every 15 s.
func pollService(t *testing.T, n int, stage string, series func(e *env, key string) fnSeries) (*env, Input, *cwTimed, Deps) {
	t.Helper()
	e, in, pl, d := parService(t, n, n)
	cw := &cwTimed{clk: e.clk}
	cw.traffic = func(string) bool { return true }
	cw.baseline = 6000 // 20 rps: above the prod threshold of the first stage (3331 in the lookback), so prod enters the canary
	cw.green = func(string) float64 { return 0 }
	cw.series = func(fn string) fnSeries {
		for k, name := range e.names {
			if name == fn {
				return series(e, k)
			}
		}
		t.Fatalf("unknown function %s", fn)
		return fnSeries{}
	}
	d.Clients.Metrics = cw
	sleep := d.Sleep
	d.Sleep = func(ctx context.Context, dur time.Duration) error {
		cw.sleeping(dur)
		return sleep(ctx, dur)
	}
	pl.hook = func(m, _ string) error {
		if m == "UpdateAlias" {
			cw.moved()
		}
		return nil
	}
	r, err := strategy.Resolve(stage, nil, strategy.Flags{Strategy: "canary"})
	if err != nil {
		t.Fatal(err)
	}
	in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyCanary, r.Policy()
	return e, in, cw, d
}

func healthy(arrive time.Duration) func(*env, string) fnSeries {
	return func(*env, string) fnSeries { return fnSeries{arrive: arrive, inv: 1000} }
}

func inconclusiveWarnings(rep Report) []string {
	var out []string
	for _, w := range rep.Warnings {
		if strings.Contains(w, "inconclusive") {
			out = append(out, w)
		}
	}
	return out
}

// Data arrives at t=30 s: the hold ends at the poll that sees the minimum of invocations (the second), not at the cap (60 s),
// with ONE GetMetricData per poll for the whole service, and every function leaves a measurement line.
func TestPollDecidesAsSoonAsTheDataArrives(t *testing.T) {
	e, in, cw, d := pollService(t, 3, "dev", healthy(30*time.Second))
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 3, "2")
	if cw.polls() != 2 || cw.perPoll[0] != 6 || cw.perPoll[1] != 6 {
		t.Fatalf("GetMetricData per poll = %v, want 2 polls of 6 queries (one call for the 3 functions)", cw.perPoll)
	}
	if n := countSleeps(e, 15*time.Second); n != 2 {
		t.Fatalf("%d poll sleeps, want 2 (t=15 and t=30; the cap is 60)", n)
	}
	if len(rep.Measurements) != 3 {
		t.Fatalf("measurements = %v", rep.Measurements)
	}
	line := regexp.MustCompile(`^canary-metrics function=svc-dev-f0\d firstDatapointAfterSec=\d+ minInvocationsAfterSec=\d+ invocations=1000 errors=0 stage=10$`)
	for _, m := range rep.Measurements {
		if !line.MatchString(m) {
			t.Fatalf("measurement line = %q", m)
		}
	}
	if w := inconclusiveWarnings(rep); len(w) != 0 {
		t.Fatalf("warnings = %v", w)
	}
	var stages int
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Kind == model.StepValidateStage {
			stages++
		}
	}
	if stages != 3 {
		t.Fatalf("%d VALIDATE_STAGE rows, want 3", stages)
	}
}

// The data never arrives. Dev: the cap (60 s, four polls) ends the hold, every function is inconclusive (a warning that names
// it) and the deploy goes on judged by the pings. Prod: fail closed, ROLLED_BACK, every alias restored.
func TestPollDataNeverArrives(t *testing.T) {
	never := healthy(-1)
	t.Run("dev is inconclusive and continues", func(t *testing.T) {
		e, in, cw, d := pollService(t, 2, "dev", never)
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "2")
		if cw.polls() != 4 {
			t.Fatalf("%d polls, want 4 (the 60 s cap every 15 s)", cw.polls())
		}
		w := inconclusiveWarnings(rep)
		if len(w) != 2 {
			t.Fatalf("warnings = %v", rep.Warnings)
		}
		for i, name := range []string{e.names["f00"], e.names["f01"]} {
			found := false
			for _, x := range w {
				found = found || (strings.Contains(x, name+": inconclusive: no metrics datapoints") && i >= 0)
			}
			if !found {
				t.Fatalf("no inconclusive warning names %s: %v", name, w)
			}
		}
		for _, m := range rep.Measurements {
			if !strings.Contains(m, "firstDatapointAfterSec=none minInvocationsAfterSec=none invocations=0 errors=0") {
				t.Fatalf("measurement line = %q", m)
			}
		}
		requireQuiet(t, e.steps(t, rep.OperationID))
	})
	t.Run("prod fails closed", func(t *testing.T) {
		e, in, cw, d := pollService(t, 2, "prod", never)
		rep, err := Deploy(t.Context(), d, in)
		if err == nil || rep.Result != string(model.OpRolledBack) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "1")
		if cw.polls() != 8 {
			t.Fatalf("%d polls, want 8 (the 120 s cap every 15 s)", cw.polls())
		}
		requireQuiet(t, e.steps(t, rep.OperationID))
		if !strings.Contains(err.Error(), "no invocation datapoints") {
			t.Fatalf("err = %v", err)
		}
	})
}

// Prod with some data but fewer invocations than the minimum at the cap is not enough data: fail closed.
func TestPollStrictWithTooFewInvocationsFailsClosed(t *testing.T) {
	e, in, _, d := pollService(t, 2, "prod", func(*env, string) fnSeries { return fnSeries{arrive: 15 * time.Second, inv: 10} })
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "1")
	if !strings.Contains(err.Error(), "of the 50 minimum invocations") {
		t.Fatalf("err = %v", err)
	}
}

// One function has data and passes; another never gets data: in dev only that one is inconclusive, and the later polls ask
// only for the function still open (one call per poll, whatever the number of functions).
func TestPollPartialOnlyTheSilentFunctionIsInconclusive(t *testing.T) {
	e, in, cw, d := pollService(t, 2, "dev", func(e *env, k string) fnSeries {
		if k == "f00" {
			return fnSeries{arrive: 15 * time.Second, inv: 1000}
		}
		return fnSeries{arrive: -1}
	})
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	if want := []int{4, 2, 2, 2}; fmt.Sprint(cw.perPoll) != fmt.Sprint(want) {
		t.Fatalf("queries per poll = %v, want %v", cw.perPoll, want)
	}
	w := inconclusiveWarnings(rep)
	if len(w) != 1 || !strings.Contains(w[0], e.names["f01"]) {
		t.Fatalf("warnings = %v", w)
	}
}

// An error rate above the threshold at the first decision fails the service at once (no waiting for the cap): the 6 close
// rules restore ALL the aliases.
func TestPollErrorRateAboveThresholdRestoresAll(t *testing.T) {
	e, in, cw, d := pollService(t, 3, "dev", func(e *env, k string) fnSeries {
		if k == "f01" {
			return fnSeries{arrive: 15 * time.Second, inv: 1000, errs: 500}
		}
		return fnSeries{arrive: 30 * time.Second, inv: 1000}
	})
	before := e.cbvState(t)
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 3, "1")
	requireQuiet(t, e.steps(t, rep.OperationID))
	requireFree(t, e.cbvState(t), before.generation+1)
	if cw.polls() != 1 {
		t.Fatalf("%d polls, want 1 (decided bad at the first)", cw.polls())
	}
}

// cutAtPoll starts the deploy and kills the process at the nth 15 s sleep of the hold (the poll that would follow never
// happens); the lease is released as if it had expired. It returns the dead session.
func cutAtPoll(t *testing.T, e *env, in Input, d Deps, cw *cwTimed, nth int) *Session {
	t.Helper()
	type cut struct{}
	var sleeps int
	sleep := d.Sleep
	d.Sleep = func(ctx context.Context, dur time.Duration) error {
		if dur == 15*time.Second {
			sleeps++
			cw.sleeping(dur)
			if sleeps == nth {
				panic(cut{})
			}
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
	requireQuiet(t, e.steps(t, s.r.opID))
	return s
}

// resumeAfterCut resumes the operation with the sleeping of the test restored. The fake's series restarts: the aliases of these
// cuts were moved by this very test just before, so a hold judged from their CONFIRMED time sees the series from its start.
func resumeAfterCut(t *testing.T, e *env, in Input, d Deps, cw *cwTimed, sleep func(context.Context, time.Duration) error) (Report, error) {
	t.Helper()
	d.Sleep = sleep
	cw.moved()
	return resumeKeepingSeries(t, e, in, d, sleep)
}

// resumeKeepingSeries is resumeAfterCut without restarting the series of the fake: what CloudWatch accumulated while nobody held.
func resumeKeepingSeries(t *testing.T, e *env, in Input, d Deps, sleep func(context.Context, time.Duration) error) (Report, error) {
	t.Helper()
	d.Sleep = sleep
	rin, _ := e.resumeInput(t, in.PackageHash)
	rin.Input.Strategy, rin.Input.Rollout, rin.Input.Resolved, rin.Input.Concurrency = in.Strategy, in.Rollout, in.Resolved, in.Concurrency
	return Resume(t.Context(), d, rin)
}

// A process that dies during the hold, after a poll that saw no data: resume derives the stage from AWS (aliases at 10
// percent) and goes on with the SAME hold, judged from the CONFIRMED time of the move that started it: the takeover waits for
// the lease, so by then the cap of the stage has passed and ONE poll reads what the new versions accumulated since the move
// (the data that arrived while nobody held), decides, and goes to 100 percent. Nothing is left open, no new window starts.
func TestPollResumeAfterACutDuringTheHoldDecidesEarly(t *testing.T) {
	e, in, cw, d := pollService(t, 2, "dev", healthy(30*time.Second))
	sleep := d.Sleep
	s := cutAtPoll(t, e, in, d, cw, 2)
	before := cw.polls()
	rep, err := resumeKeepingSeries(t, e, in, d, sleep)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	requireQuiet(t, e.steps(t, s.r.opID))
	if got := cw.polls() - before; got != 1 {
		t.Fatalf("the resumed hold polled %d times, want 1 (the window is not restarted: one read of what accumulated since the move)", got)
	}
	if len(rep.Measurements) != 2 || len(inconclusiveWarnings(rep)) != 0 {
		t.Fatalf("measurements %v warnings %v", rep.Measurements, rep.Warnings)
	}
	stages := 0
	for _, r := range e.steps(t, s.r.opID) {
		if r.Kind == model.StepValidateStage {
			stages++
		}
	}
	if stages != 2 {
		t.Fatalf("%d VALIDATE_STAGE rows, want 2", stages)
	}
}

// Cut right after the move to the stage, before any poll: the aliases are at 10 percent and no VALIDATE_STAGE row exists.
func TestPollResumeAfterTheStageMoveBeforeTheFirstPoll(t *testing.T) {
	e, in, cw, d := pollService(t, 2, "dev", healthy(15*time.Second))
	sleep := d.Sleep
	s := cutAtPoll(t, e, in, d, cw, 1)
	if cw.polls() != 0 {
		t.Fatalf("%d polls before the cut", cw.polls())
	}
	rep, err := resumeAfterCut(t, e, in, d, cw, sleep)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	requireQuiet(t, e.steps(t, s.r.opID))
	if cw.polls() != 1 || len(rep.Measurements) != 2 {
		t.Fatalf("polls %v measurements %v", cw.perPoll, rep.Measurements)
	}
}

// Cut in the middle of the stage: one alias is at 10 percent and the other never moved. Resume moves the straggler to the
// stage in the pool, holds once for both and finishes.
func TestPollResumeMovesTheStraggler(t *testing.T) {
	e, in, cw, d := pollService(t, 2, "dev", healthy(15*time.Second))
	sleep := d.Sleep
	s := cutAtPoll(t, e, in, d, cw, 1)
	// f01 had not been moved yet: its alias is back on the baseline version.
	_, err := e.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(e.names["f01"]), Name: aws.String("live"),
		FunctionVersion: aws.String("1"), RoutingConfig: &lambdatypes.AliasRoutingConfiguration{}})
	if err != nil {
		t.Fatal(err)
	}
	rep, rerr := resumeAfterCut(t, e, in, d, cw, sleep)
	if rerr != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", rerr, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	requireQuiet(t, e.steps(t, s.r.opID))
	if cw.polls() != 1 || cw.perPoll[0] != 4 {
		t.Fatalf("polls %v, want one with both functions", cw.perPoll)
	}
}

// The cap through resume: the data never arrives. Dev is inconclusive (warning, continues); prod fails closed and reverts.
func TestPollResumeCapWithoutData(t *testing.T) {
	t.Run("dev", func(t *testing.T) {
		e, in, cw, d := pollService(t, 2, "dev", healthy(-1))
		sleep := d.Sleep
		s := cutAtPoll(t, e, in, d, cw, 2)
		rep, err := resumeAfterCut(t, e, in, d, cw, sleep)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Resume: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "2")
		requireQuiet(t, e.steps(t, s.r.opID))
		if w := inconclusiveWarnings(rep); len(w) != 2 {
			t.Fatalf("warnings = %v", rep.Warnings)
		}
	})
	t.Run("prod", func(t *testing.T) {
		e, in, cw, d := pollService(t, 2, "prod", healthy(-1))
		sleep := d.Sleep
		s := cutAtPoll(t, e, in, d, cw, 2)
		rep, err := resumeAfterCut(t, e, in, d, cw, sleep)
		if err == nil || rep.Result != string(model.OpRolledBack) {
			t.Fatalf("Resume: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "1")
		requireQuiet(t, e.steps(t, s.r.opID))
	})
}

// 25 functions (the most the pool takes) are still ONE hold and ONE GetMetricData per poll.
func TestPoll50FunctionsOneCallPerPoll(t *testing.T) {
	e, in, cw, d := pollService(t, 25, "dev", healthy(15*time.Second))
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 25, "2")
	if cw.polls() != 1 || cw.perPoll[0] != 50 || len(rep.Measurements) != 25 {
		t.Fatalf("polls %v, measurements %d", cw.perPoll, len(rep.Measurements))
	}
}
