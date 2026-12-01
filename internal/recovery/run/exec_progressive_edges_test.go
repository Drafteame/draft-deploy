package run

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// cwDown reads the baseline and fails every GetMetricData: CloudWatch cannot be read during the stages.
type cwDown struct{ cwBatch }

func (*cwDown) GetMetricData(context.Context, *cloudwatch.GetMetricDataInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	return nil, errors.New("cloudwatch down")
}

// A strict stage never approves real traffic blind: when no poll of a stage could read CloudWatch the deploy reverts. A relaxed
// stage has nothing to judge with and goes on (having no data is not a failure).
func TestProgressiveUnreadableCloudWatchByStage(t *testing.T) {
	t.Run("prod reverts", func(t *testing.T) {
		e, in, _, d := progService(t, 2, healthy(-1))
		down := &cwDown{}
		down.traffic, down.baseline, down.green = func(string) bool { return true }, 6000, func(string) float64 { return 0 }
		d.Clients.Metrics = down
		rep, err := Deploy(t.Context(), d, in)
		if err == nil || rep.Result != string(model.OpRolledBack) || !strings.Contains(err.Error(), "CloudWatch cannot be read") {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "1")
	})
	t.Run("dev goes on", func(t *testing.T) {
		e, in, _, d := pollService(t, 2, "dev", healthy(-1))
		r, err := strategy.Resolve("dev", nil, strategy.Flags{Strategy: "gradual"})
		if err != nil {
			t.Fatal(err)
		}
		in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyGradual, r.Policy()
		down := &cwDown{}
		down.traffic, down.baseline, down.green = func(string) bool { return true }, 6000, func(string) float64 { return 0 }
		d.Clients.Metrics = down
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "2")
	})
}

// cwEdge shows ONE bucket of the new version that started 30 s before the end of the read (a partial bucket by the 64 s
// ingestion rule): 1000 invocations and one error. The old version shows nothing.
type cwEdge struct{ cwBatch }

func (*cwEdge) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	out := &cloudwatch.GetMetricDataOutput{}
	for _, q := range in.MetricDataQueries {
		r := cwtypes.MetricDataResult{Id: q.Id}
		blue := false
		for _, d := range q.MetricStat.Metric.Dimensions {
			blue = blue || (aws.ToString(d.Name) == "ExecutedVersion" && aws.ToString(d.Value) == "1")
		}
		if !blue {
			v := 1000.0
			if aws.ToString(q.MetricStat.Metric.MetricName) == "Errors" {
				v = 1
			}
			r.Values, r.Timestamps = []float64{v}, []time.Time{aws.ToTime(in.EndTime).Add(-30 * time.Second)}
		}
		out.MetricDataResults = append(out.MetricDataResults, r)
	}
	return out, nil
}

// Only the buckets that started at least 64 s ago are complete in a strict stage: a partial bucket with plenty of invocations
// does not make the rate judgeable, so its one error fails. A relaxed stage counts every bucket as complete and judges the
// rate (0.1%, within the threshold).
func TestProgressiveCompleteBucketsAreStrictOnly(t *testing.T) {
	edge := func() *cwEdge {
		c := &cwEdge{}
		c.traffic, c.baseline, c.green = func(string) bool { return true }, 6000, func(string) float64 { return 0 }
		return c
	}
	t.Run("prod: the partial bucket cannot be judged by its rate", func(t *testing.T) {
		e, in, _, d := progService(t, 2, healthy(-1))
		d.Clients.Metrics = edge()
		rep, err := Deploy(t.Context(), d, in)
		if err == nil || rep.Result != string(model.OpRolledBack) || !strings.Contains(err.Error(), "errors before its error rate could be judged") {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "1")
	})
	t.Run("dev: every bucket counts", func(t *testing.T) {
		e, in, _, d := pollService(t, 2, "dev", healthy(-1))
		r, err := strategy.Resolve("dev", nil, strategy.Flags{Strategy: "gradual"})
		if err != nil {
			t.Fatal(err)
		}
		in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyGradual, r.Policy()
		d.Clients.Metrics = edge()
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "2")
	})
}

// The early decision of a canary at its edges: exactly minInvocations decides (the hold ends at the first poll), and an error
// rate exactly at the threshold passes (only a rate above it fails).
func TestCanaryDecisionEdges(t *testing.T) {
	t.Run("exactly the minimum invocations decides at once", func(t *testing.T) {
		e, in, cw, d := pollService(t, 2, "dev", func(*env, string) fnSeries { return fnSeries{arrive: 15 * time.Second, inv: 50} })
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		e.requireAliasesOn(t, 2, "2")
		if cw.polls() != 1 || len(inconclusiveWarnings(rep)) != 0 {
			t.Fatalf("%d polls, warnings %v: want a decision at the first poll", cw.polls(), rep.Warnings)
		}
	})
	t.Run("a rate exactly at the threshold passes", func(t *testing.T) {
		_, in, _, d := pollService(t, 2, "dev", func(*env, string) fnSeries { return fnSeries{arrive: 15 * time.Second, inv: 1000, errs: 7.5} })
		if in.Resolved.ErrorThreshold != 0.0075 {
			t.Fatalf("the default threshold is %v", in.Resolved.ErrorThreshold)
		}
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
	})
	t.Run("a function exactly at the threshold does not cut the wait for the others", func(t *testing.T) {
		_, in, cw, d := pollService(t, 2, "dev", func(_ *env, k string) fnSeries {
			if k == "f00" {
				return fnSeries{arrive: 15 * time.Second, inv: 1000, errs: 7.5}
			}
			return fnSeries{arrive: 45 * time.Second, inv: 1000}
		})
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		if cw.polls() != 3 {
			t.Fatalf("%d polls, want 3 (the hold waits for the second function)", cw.polls())
		}
	})
	t.Run("a rate above the threshold fails", func(t *testing.T) {
		_, in, _, d := pollService(t, 2, "dev", func(*env, string) fnSeries { return fnSeries{arrive: 15 * time.Second, inv: 1000, errs: 8} })
		rep, err := Deploy(t.Context(), d, in)
		if err == nil || rep.Result != string(model.OpRolledBack) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
	})
}
