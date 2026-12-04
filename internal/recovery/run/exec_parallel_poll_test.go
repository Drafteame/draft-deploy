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
// 15 s (a count of the polls, not the virtual clock: the clock also moves for the waits that are not the hold).
type cwTimed struct {
	cwBatch
	clk    *vclock
	series func(fn string) fnSeries

	mu2      sync.Mutex
	polled   int
	holdOpen bool
	moves    int
	// perPoll is the number of queries of each GetMetricData call.
	perPoll []int
	// starts are the StartTime of every GetMetricData call.
	starts []time.Time
}

// moved says an alias moved: the next 15 s sleep is the start of a hold, and its start is "the alias move" of the series.
func (m *cwTimed) moved() { m.mu2.Lock(); m.holdOpen = false; m.moves++; m.mu2.Unlock() }

func (m *cwTimed) movesSeen() int { m.mu2.Lock(); defer m.mu2.Unlock(); return m.moves }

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

// pollService is a one-step gradual service (10 percent, then 100) of n functions on the given stage: the stage dwells its hold, polled every 15 s.
func pollService(t *testing.T, n int, stage string, series func(e *env, key string) fnSeries) (*env, Input, *cwTimed, Deps) {
	t.Helper()
	e, in, pl, d := parService(t, n, n)
	cw := &cwTimed{clk: e.clk}
	cw.traffic = func(string) bool { return true }
	cw.baseline = 6000 // 20 rps: above the prod threshold of the first stage (3331 in the lookback), so prod enters the rollout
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
	r, err := strategy.Resolve(stage, nil, strategy.Flags{Strategy: "gradual", Steps: []int{10}})
	if err != nil {
		t.Fatal(err)
	}
	in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyGradual, r.Policy()
	return e, in, cw, d
}

func healthy(arrive time.Duration) func(*env, string) fnSeries {
	return func(*env, string) fnSeries { return fnSeries{arrive: arrive, inv: 1000} }
}

// Data arrives at t=30 s. The stage dwells its whole 45 s hold (three 15 s polls), with ONE GetMetricData per poll for the
// whole service (the new and the old version of the 3 functions: 12 queries), and every function leaves a measurement line.
func TestPollReadsOncePerPollForTheWholeService(t *testing.T) {
	e, in, cw, d := pollService(t, 3, "dev", healthy(30*time.Second))
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 3, "2")
	if cw.polls() != 3 || cw.perPoll[0] != 12 || cw.perPoll[1] != 12 || cw.perPoll[2] != 12 {
		t.Fatalf("GetMetricData per poll = %v, want 3 polls of 12 queries (one call for the 3 functions)", cw.perPoll)
	}
	if n := countSleeps(e, 15*time.Second); n != 3 {
		t.Fatalf("%d poll sleeps, want 3 (t=15, 30 and 45: the stage dwells its whole hold)", n)
	}
	if len(rep.Measurements) != 3 {
		t.Fatalf("measurements = %v", rep.Measurements)
	}
	line := regexp.MustCompile(`^stage-metrics function=svc-dev-f0\d firstDatapointAfterSec=\d+ minInvocationsAfterSec=\d+ invocations=1000 errors=0 stage=10$`)
	for _, m := range rep.Measurements {
		if !line.MatchString(m) {
			t.Fatalf("measurement line = %q", m)
		}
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
func TestPollResumeAfterACutDuringTheHoldReadsWhatAccumulated(t *testing.T) {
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
	if len(rep.Measurements) != 2 {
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
	if cw.polls() != 3 || cw.perPoll[0] != 8 {
		t.Fatalf("polls %v, want the hold of the stage in three polls, each with both functions", cw.perPoll)
	}
}

// 25 functions (the most the pool takes) are still ONE hold and ONE GetMetricData per poll (4 queries per function).
func TestPoll50FunctionsOneCallPerPoll(t *testing.T) {
	e, in, cw, d := pollService(t, 25, "dev", healthy(15*time.Second))
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 25, "2")
	if cw.polls() != 3 || cw.perPoll[0] != 100 || len(rep.Measurements) != 25 {
		t.Fatalf("polls %v, measurements %d", cw.perPoll, len(rep.Measurements))
	}
}

// bakeService is pollService with a 60 s bake. The new version shows no data during stage 10 (the first stage gives up
// waiting for it in dev) and, from the move to 100 on, `bakeArrive` after the move (negative: never).
func bakeService(t *testing.T, bakeArrive time.Duration) (*env, Input, *cwTimed, Deps) {
	t.Helper()
	var cw *cwTimed
	e, in, c, d := pollService(t, 3, "dev", func(*env, string) fnSeries {
		if cw.movesSeen() > 3 {
			return fnSeries{arrive: bakeArrive, inv: 40}
		}
		return fnSeries{arrive: -1}
	})
	cw = c
	bake := 60
	r, err := strategy.Resolve("dev", nil, strategy.Flags{Strategy: "gradual", Steps: []int{10}, BakeSeconds: &bake})
	if err != nil {
		t.Fatal(err)
	}
	in.Resolved, in.Rollout = &r, r.Policy()
	return e, in, c, d
}

// CloudWatch publishes the datapoint of the new version 30 s into the bake, long after a single read of 20 s would have
// looked: the bake polls and waits for it, it is not a failure while hold remains.
func TestBakeWaitsForALateDatapoint(t *testing.T) {
	e, in, cw, d := bakeService(t, 30*time.Second)
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 3, "2")
	var bakeLine string
	for _, m := range rep.Measurements {
		if strings.Contains(m, "bake=true") {
			bakeLine = m
		}
	}
	if !strings.Contains(bakeLine, "invocations=40") || !strings.Contains(bakeLine, "stage=100") {
		t.Fatalf("bake measurement = %q (all: %v, polls %d)", bakeLine, rep.Measurements, cw.polls())
	}
}

// At the cap of the bake a function with traffic and not one datapoint fails, and says what blue did in the same range.
func TestBakeWithoutAnyDatapointFailsAtTheCap(t *testing.T) {
	_, in, _, d := bakeService(t, -1)
	rep, err := Deploy(t.Context(), d, in)
	if err == nil && rep.Result == string(model.OpSucceeded) {
		t.Fatalf("a bake with no datapoint at all succeeded: %+v", rep)
	}
	msg := fmt.Sprint(err, rep.FailReason)
	if !strings.Contains(msg, "no invocation datapoints for green over the rollout") || !strings.Contains(msg, "blue had") {
		t.Fatalf("error = %q", msg)
	}
}
