package alias_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// tsCW answers GetMetricData with three 1-minute buckets (the last one the partial bucket) and their timestamps.
type tsCW struct {
	fakeCW
	t0 time.Time
}

func (c *tsCW) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	var out []cwtypes.MetricDataResult
	for _, q := range in.MetricDataQueries {
		vals := []float64{40, 30, 20} // invocations per bucket
		if aws.ToString(q.MetricStat.Metric.MetricName) == "Errors" {
			vals = []float64{0, 0, 2}
		}
		out = append(out, cwtypes.MetricDataResult{Id: q.Id, Values: vals,
			Timestamps: []time.Time{c.t0, c.t0.Add(time.Minute), c.t0.Add(2 * time.Minute)}})
	}
	return &cloudwatch.GetMetricDataOutput{MetricDataResults: out}, nil
}

// The cumulative read keeps the partial bucket in the totals and splits out the complete ones.
func TestReadCumulativeSplitsCompleteBuckets(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	cw := &tsCW{t0: t0}
	ctl, err := alias.New(alias.Config{Engine: e.eng, Steps: e.store, PK: pk, OpID: opID, Lambda: e.lam, Invoker: e.lam, Metrics: cw, Clock: e.clock})
	if err != nil {
		t.Fatal(err)
	}
	qs := []alias.WindowQuery{{Function: "f", Version: "2"}}
	// the buckets that start at or before 10:01 are complete: the last one (10:02) is partial
	got, err := ctl.ReadCumulative(t.Context(), live, qs, t0, t0.Add(150*time.Second), t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	w := got["f"]
	if !w.Cumulative || w.Invocations != 90 || w.Errors != 2 || w.CompleteInvocations != 70 || w.CompleteErrors != 0 || w.CompleteDatapoints != 2 {
		t.Fatalf("%+v", w)
	}
	// no cutoff: everything counts as complete
	got, _ = ctl.ReadCumulative(t.Context(), live, qs, t0, t0.Add(150*time.Second), time.Time{})
	if w = got["f"]; w.CompleteInvocations != 90 || w.CompleteErrors != 2 {
		t.Fatalf("no cutoff: %+v", w)
	}
}

// The judgment of a stage from a cumulative read: any error fails until the error rate can be judged (complete buckets
// hold the minimum invocations), then the rate decides; having no data is never a failure; low traffic: any error.
func TestValidateStageCumulativeJudgment(t *testing.T) {
	t.Parallel()
	rollout := func(strict bool) deployer.RolloutConfig {
		c := cfg()
		c.Strict = strict
		return c
	}
	cases := []struct {
		name    string
		strict  bool
		traffic telemetry.TrafficClass
		w       alias.WindowRead
		wantErr string
	}{
		{"no data, strict", true, telemetry.TrafficWithTraffic, alias.WindowRead{Min: 50}, ""},
		{"few invocations, no error", true, telemetry.TrafficWithTraffic, alias.WindowRead{Min: 50, Invocations: 10, Datapoints: 1, CompleteInvocations: 10, CompleteDatapoints: 1}, ""},
		{"partial bucket error before the minimum", true, telemetry.TrafficWithTraffic, alias.WindowRead{Min: 50, Errors: 1, Invocations: 10, Datapoints: 1}, "errors before its error rate could be judged"},
		{"error rate within the threshold across stages", true, telemetry.TrafficWithTraffic,
			alias.WindowRead{Min: 50, Errors: 1, Invocations: 400, Datapoints: 3, CompleteErrors: 1, CompleteInvocations: 400, CompleteDatapoints: 3}, ""},
		{"error rate above the threshold across stages", true, telemetry.TrafficWithTraffic,
			alias.WindowRead{Min: 50, Errors: 10, Invocations: 400, Datapoints: 3, CompleteErrors: 10, CompleteInvocations: 400, CompleteDatapoints: 3}, "error rate"},
		{"minimum reached only by partial buckets", true, telemetry.TrafficWithTraffic,
			alias.WindowRead{Min: 50, Errors: 1, Invocations: 80, Datapoints: 2, CompleteInvocations: 30, CompleteDatapoints: 1}, "errors before its error rate could be judged"},
		{"low traffic, no data", true, telemetry.TrafficLow, alias.WindowRead{Min: 50}, ""},
		{"low traffic, one error", true, telemetry.TrafficLow, alias.WindowRead{Min: 50, Errors: 1, Invocations: 5, Datapoints: 1}, "low traffic"},
		{"dev with traffic, rate over complete (all) buckets", false, telemetry.TrafficWithTraffic,
			alias.WindowRead{Min: 50, Errors: 10, Invocations: 400, Datapoints: 3, CompleteErrors: 10, CompleteInvocations: 400, CompleteDatapoints: 3}, "error rate"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			ctl, err := alias.New(alias.Config{Engine: e.eng, Steps: e.store, PK: pk, OpID: opID, Lambda: e.lam, Invoker: e.lam, Metrics: e.cw, Clock: e.clock, Rollout: rollout(c.strict)})
			if err != nil {
				t.Fatal(err)
			}
			c.w.Cumulative = true
			err = ctl.ValidateStageFromWindow(t.Context(), e.params(false), alias.Baseline{BlueVersion: "1", Traffic: c.traffic}, &c.w)
			if (err == nil) != (c.wantErr == "") || (err != nil && !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}

// RateFails: over the threshold AND more than double the old version's rate over the same range; the threshold alone when the
// old version has no data.
func TestRateFailsComparesWithTheOldVersion(t *testing.T) {
	t.Parallel()
	const threshold = 0.0075
	w := func(newErr, newInv, blueErr, blueInv float64, blueDP int) alias.WindowRead {
		return alias.WindowRead{Errors: newErr, Invocations: newInv, Datapoints: 1, BlueErrors: blueErr, BlueInvocations: blueInv, BlueDatapoints: blueDP}
	}
	for _, c := range []struct {
		name string
		w    alias.WindowRead
		want bool
	}{
		{"new 1%, old 0%", w(1, 100, 0, 1000, 1), true},
		{"new 1%, old 2%", w(1, 100, 20, 1000, 1), false},
		{"new 1%, old 0.4%: over the threshold and more than double", w(1, 100, 4, 1000, 1), true},
		{"new 1%, old 0.5%: exactly double is not more than double", w(1, 100, 5, 1000, 1), false},
		{"new 1%, old 0.8%: over the threshold, not double", w(1, 100, 8, 1000, 1), false},
		{"new 0.5%, old 0%: within the threshold", w(1, 200, 0, 1000, 1), false},
		{"new 1%, the old one without data: threshold alone", w(1, 100, 0, 0, 0), true},
		{"new 0.5%, the old one without data", w(1, 200, 0, 0, 0), false},
		{"no invocations", alias.WindowRead{}, false},
	} {
		if got := c.w.RateFails(threshold); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// the same rule through the stage judgment
	e := newEnv(t, false)
	ctl, err := alias.New(alias.Config{Engine: e.eng, Steps: e.store, PK: pk, OpID: opID, Lambda: e.lam, Invoker: e.lam, Metrics: e.cw, Clock: e.clock, Rollout: cfg()})
	if err != nil {
		t.Fatal(err)
	}
	r := w(1, 100, 20, 1000, 1)
	r.Cumulative, r.Min, r.CompleteInvocations, r.CompleteDatapoints = true, 50, 100, 1
	if err := ctl.ValidateStageFromWindow(t.Context(), e.params(false), alias.Baseline{BlueVersion: "1", Traffic: telemetry.TrafficWithTraffic}, &r); err != nil {
		t.Fatalf("new 1%% with old 2%%: %v", err)
	}
}

// The edges of the cumulative verdicts: the old version with datapoints that hold no invocation does not make a rate (the
// threshold alone judges), exactly the minimum in complete buckets can be judged, and a function judged by the healthcheck
// only fails on ANY error whatever its rate.
func TestCumulativeVerdictEdges(t *testing.T) {
	t.Parallel()
	const threshold = 0.0075
	if w := (alias.WindowRead{Errors: 1, Invocations: 100, BlueDatapoints: 3, BlueInvocations: 0}); !w.RateFails(threshold) {
		t.Error("the old version has datapoints but no invocation: the threshold alone must judge (new 1% fails)")
	}
	if w := (alias.WindowRead{Errors: 1, Invocations: 100, BlueInvocations: 500, BlueErrors: 50}); !w.RateFails(threshold) {
		t.Error("the old version has invocations but no datapoint: the threshold alone must judge (new 1% fails)")
	}
	at := alias.WindowRead{Min: 50, CompleteInvocations: 50, CompleteDatapoints: 1}
	if !at.Judgeable() {
		t.Error("exactly the minimum invocations in complete buckets can be judged")
	}
	below := alias.WindowRead{Min: 50, CompleteInvocations: 49, CompleteDatapoints: 1}
	if below.Judgeable() {
		t.Error("one invocation below the minimum cannot be judged")
	}
	// one error in 10000 invocations: a rate far within the threshold, still a failure for a low traffic function
	low := alias.WindowRead{Min: 50, Errors: 1, Invocations: 10000, Datapoints: 5, CompleteInvocations: 10000, CompleteDatapoints: 5}
	if !low.Failing(true, threshold) {
		t.Error("a low traffic function fails on any error")
	}
	if low.Failing(false, threshold) {
		t.Error("a function with traffic whose rate can be judged passes within the threshold")
	}
}
