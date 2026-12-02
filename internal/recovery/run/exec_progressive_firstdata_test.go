package run

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// The first stage of the progressive plan waits for the first datapoint of the new version (strategy.FirstDatapointMaxWait).
// Evidence: in a real dev run the first datapoint of the new version series showed up about 65 s after the first alias move,
// past the 45 s hold of the 5% stage.

// cwRun answers GetMetricData by the number of polls of the whole run (each poll is 15 s of hold, and the first stage is the first
// to poll): the new version of a function shows its datapoint once polls*15 s >= arrive, and from then on it keeps it.
type cwRun struct {
	cwBatch
	series func(fn string) fnSeries
	mu2    sync.Mutex
	n      int
}

func (m *cwRun) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	m.mu2.Lock()
	m.n++
	elapsed := time.Duration(m.n) * 15 * time.Second
	m.mu2.Unlock()
	out := &cloudwatch.GetMetricDataOutput{}
	for _, q := range in.MetricDataQueries {
		fn, blue := "", false
		for _, d := range q.MetricStat.Metric.Dimensions {
			switch aws.ToString(d.Name) {
			case "FunctionName":
				fn = aws.ToString(d.Value)
			case "ExecutedVersion":
				blue = aws.ToString(d.Value) == "1"
			}
		}
		s := m.series(fn)
		r := cwtypes.MetricDataResult{Id: q.Id}
		if !blue && s.arrive >= 0 && elapsed >= s.arrive {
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

func (m *cwRun) polls() int { m.mu2.Lock(); defer m.mu2.Unlock(); return m.n }

// firstDataService is the prod progressive plan (4 holding stages of 45 s, or hold seconds when given) over cwRun.
func firstDataService(t *testing.T, traffic func(string) bool, hold *int, series func(key string) fnSeries) (*env, Input, *cwRun, Deps) {
	t.Helper()
	e, in, _, d := progService(t, 2, healthy(-1))
	if hold != nil {
		r, err := strategy.Resolve("prod", nil, strategy.Flags{StepSeconds: hold})
		if err != nil {
			t.Fatal(err)
		}
		in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyGradual, r.Policy()
	}
	cw := &cwRun{series: func(fn string) fnSeries {
		for k, name := range e.names {
			if name == fn {
				return series(k)
			}
		}
		t.Fatalf("unknown function %s", fn)
		return fnSeries{}
	}}
	cw.traffic, cw.baseline, cw.green = traffic, 6000, func(string) float64 { return 0 }
	d.Clients.Metrics = cw
	return e, in, cw, d
}

func allTraffic(string) bool { return true }

// (1) The first datapoint is visible at 65 s: the 5% stage waits for it (the poll at 75 s, not the 45 s hold) and then the
// other three stages dwell their normal 45 s: 5 + 3 + 3 + 3 polls of 15 s.
func TestProgressiveFirstStageWaitsForTheFirstDatapoint(t *testing.T) {
	e, in, cw, d := firstDataService(t, allTraffic, nil, func(string) fnSeries { return fnSeries{arrive: 65 * time.Second, inv: 1000} })
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	if cw.polls() != 5+3+3+3 || countSleeps(e, 15*time.Second) != 14 {
		t.Fatalf("%d polls and %d sleeps of 15 s, want 14 (75 s in the first stage, 45 s in each of the other three)", cw.polls(), countSleeps(e, 15*time.Second))
	}
}

// (2) No datapoint ever: the first stage advances at the 90 s maximum, the plan completes with no failure, and the later stages
// are not extended (6 + 3 + 3 + 3 polls).
func TestProgressiveFirstStageStopsWaitingAtTheMaximum(t *testing.T) {
	e, in, cw, d := firstDataService(t, allTraffic, nil, func(string) fnSeries { return fnSeries{arrive: -1} })
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	if cw.polls() != 6+3+3+3 {
		t.Fatalf("%d polls, want 15 (90 s in the first stage, 45 s in the others)", cw.polls())
	}
	if len(rep.Warnings) != 0 {
		t.Fatalf("warnings %v", rep.Warnings)
	}
}

// (3) An error in the first datapoint (visible at 65 s): the poll that sees it is judged and the deploy rolls back during the
// first stage, with no second move.
func TestProgressiveErrorInTheFirstDatapointRollsBackAtTheFirstStage(t *testing.T) {
	e, in, cw, d := firstDataService(t, allTraffic, nil, func(k string) fnSeries {
		if k == "f01" {
			return fnSeries{arrive: 65 * time.Second, inv: 10, errs: 1}
		}
		return fnSeries{arrive: 65 * time.Second, inv: 1000}
	})
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "1")
	if cw.polls() != 5 {
		t.Fatalf("%d polls, want 5 (the poll at 75 s saw the error: no second stage)", cw.polls())
	}
	if !strings.Contains(err.Error(), "errors before its error rate could be judged") {
		t.Fatalf("err = %v", err)
	}
	for _, r := range e.steps(t, rep.OperationID) {
		var m moveDesired
		if r.Kind == model.StepUpdateAlias && json.Unmarshal([]byte(r.Desired), &m) == nil && m.GreenPercent == 20 {
			t.Fatalf("the second stage was moved: %+v", r)
		}
	}
}

// (4) A function judged by the healthcheck only (low traffic) never waits: with no data at all for it, and the other one
// seen at 15 s, the first stage lasts its 45 s hold.
func TestProgressiveLowTrafficFunctionDoesNotMakeTheFirstStageWait(t *testing.T) {
	e, in, cw, d := firstDataService(t, func(fn string) bool { return strings.HasSuffix(fn, "f00") }, nil, func(k string) fnSeries {
		if k == "f01" {
			return fnSeries{arrive: -1}
		}
		return fnSeries{arrive: 15 * time.Second, inv: 1000}
	})
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	if cw.polls() != 12 {
		t.Fatalf("%d polls, want 12 (45 s in every stage)", cw.polls())
	}
}

// A hold above the maximum is never shortened: a 120 s hold dwells 120 s in every stage, with or without data.
func TestProgressiveFirstStageHoldLongerThanTheMaximumDominates(t *testing.T) {
	hold := 120
	e, in, cw, d := firstDataService(t, allTraffic, &hold, func(string) fnSeries { return fnSeries{arrive: 65 * time.Second, inv: 1000} })
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	if want := len(in.Resolved.Steps) * 8; cw.polls() != want {
		t.Fatalf("%d polls, want %d (8 per stage)", cw.polls(), want)
	}
}
