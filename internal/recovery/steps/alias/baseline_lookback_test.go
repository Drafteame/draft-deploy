package alias_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// bucketCW is a CloudWatch of 1-minute buckets: GetMetricStatistics returns one datapoint per bucket whose minute lies in
// [start, end) (start floored to the minute), as CloudWatch does with Period 60.
type bucketCW struct {
	fakeCW
	buckets map[time.Time]float64 // minute start -> invocations of the blue version
	reads   []time.Duration       // end - start of each read
}

func (b *bucketCW) GetMetricStatistics(_ context.Context, in *cloudwatch.GetMetricStatisticsInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	start, end := aws.ToTime(in.StartTime).Truncate(time.Minute), aws.ToTime(in.EndTime)
	b.reads = append(b.reads, end.Sub(start))
	out := &cloudwatch.GetMetricStatisticsOutput{}
	if aws.ToString(in.MetricName) != "Invocations" {
		return out, nil
	}
	for m, v := range b.buckets {
		if !m.Before(start) && m.Before(end) {
			out.Datapoints = append(out.Datapoints, cwtypes.Datapoint{Sum: aws.Float64(v)})
		}
	}
	return out, nil
}

func (e *env) baselineWith(t *testing.T, cw alias.Metrics, rollout deployer.RolloutConfig) alias.Baseline {
	t.Helper()
	c, err := alias.New(alias.Config{
		Engine: e.eng, Steps: e.store, PK: pk, OpID: opID, Lambda: e.lam, Invoker: e.lam, Metrics: cw, Clock: e.clock, Rollout: rollout,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Baseline(t.Context(), e.params(true))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func lookbackPolicy(window time.Duration) deployer.RolloutConfig {
	c := deployer.DefaultRolloutConfig()
	c.EvaluationWindow, c.MetricsDelay, c.TrafficLookback = window, 30*time.Second, 300*time.Second
	return c
}

// The classification reads its OWN lookback: the evaluation window (30 s, 60 s, 20 s) no longer changes it,
// whatever the alignment of the 1-minute buckets is.
func TestBaselineTrafficUsesTheLookbackNotTheEvaluationWindow(t *testing.T) {
	t.Parallel()
	for _, offset := range []time.Duration{0, 7 * time.Second, 31 * time.Second, 59 * time.Second} { // bucket alignment
		for _, window := range []time.Duration{20 * time.Second, 30 * time.Second, 60 * time.Second} {
			e := newEnv(t, false)
			e.clock.now = e.clock.now.Add(offset)
			cw := &bucketCW{buckets: map[time.Time]float64{}}
			// ~20 per second of traffic in every minute of the last 6: 1200 per bucket.
			for i := 1; i <= 6; i++ {
				cw.buckets[e.clock.Now().Truncate(time.Minute).Add(-time.Duration(i)*time.Minute)] = 1200
			}
			b := e.baselineWith(t, cw, lookbackPolicy(window))
			if b.Traffic != telemetry.TrafficWithTraffic || b.WindowS != 300 || b.Invocations < 50 {
				t.Fatalf("offset %s window %s: %+v", offset, window, b)
			}
			if got := cw.reads[0]; got < 300*time.Second || got > 360*time.Second {
				t.Fatalf("offset %s window %s: read %s, want the 300 s lookback (to its minute)", offset, window, got)
			}
		}
	}
}

// The blue version must have gathered ceil(rps_95 * lookback) invocations to enter a rollout: 3331 in 300 s for the reference
// stage (10 percent, 120 s cap) (about 11.1 rps), not minInvocations. 5 rps (1500) is low traffic and goes to the healthcheck only;
// 3330 is still low, 3331 has traffic. The total is spread over two buckets.
func TestBaselineTrafficTotalOverTheLookback(t *testing.T) {
	t.Parallel()
	strict := lookbackPolicy(30 * time.Second)
	strict.Steps, strict.Interval, strict.Strict = []int{10, 100}, 120*time.Second, true
	for _, tc := range []struct {
		name  string
		total float64
		want  telemetry.TrafficClass
	}{
		{"50 (the old minimum)", 50, telemetry.TrafficLow},
		{"5 rps", 1500, telemetry.TrafficLow},
		{"just below the threshold", 3330, telemetry.TrafficLow},
		{"the threshold", 3331, telemetry.TrafficWithTraffic},
		{"20 rps", 6000, telemetry.TrafficWithTraffic},
	} {
		e := newEnv(t, false)
		now := e.clock.Now().Truncate(time.Minute)
		cw := &bucketCW{buckets: map[time.Time]float64{
			now.Add(-2 * time.Minute): tc.total - 10, now.Add(-4 * time.Minute): 10,
		}}
		b := e.baselineWith(t, cw, strict)
		if b.Traffic != tc.want || b.Invocations != int64(tc.total) {
			t.Fatalf("%s: %+v", tc.name, b)
		}
	}
}

// No datapoint in the lookback is low traffic (and an old datapoint outside it does not count).
func TestBaselineTrafficNoDatapointsIsLow(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	cw := &bucketCW{buckets: map[time.Time]float64{e.clock.Now().Truncate(time.Minute).Add(-20 * time.Minute): 5000}}
	if b := e.baselineWith(t, cw, lookbackPolicy(30*time.Second)); b.Traffic != telemetry.TrafficLow || b.Invocations != 0 {
		t.Fatalf("%+v", b)
	}
}

// The lookback ends about 60 s before now (ingestion): the minute that is still filling does not count.
func TestBaselineTrafficLookbackEndsBeforeNow(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.clock.now = e.clock.now.Add(30 * time.Second)                                            // 10:00:30
	cw := &bucketCW{buckets: map[time.Time]float64{e.clock.Now().Truncate(time.Minute): 5000}} // the current minute
	if b := e.baselineWith(t, cw, lookbackPolicy(30*time.Second)); b.Traffic != telemetry.TrafficLow {
		t.Fatalf("the current minute was read: %+v", b)
	}
}

// Without a TrafficLookback (the classic path and direct) the evaluation window is read as always.
func TestBaselineWithoutLookbackKeepsTheEvaluationWindow(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	cw := &bucketCW{buckets: map[time.Time]float64{}}
	c := deployer.DefaultRolloutConfig()
	b := e.baselineWith(t, cw, c)
	if b.WindowS != int64(c.EvaluationWindow/time.Second) {
		t.Fatalf("WindowS = %d", b.WindowS)
	}
}

// The rps_95 rule applies to strict stages only. 100 invocations in the lookback are above minInvocations (50) and below the
// prod threshold (3331 for the reference stage of 10 percent with a 120 s cap): dev and feature classify them with traffic, prod as low.
func TestBaselineClassificationRuleByStage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		stage string
		total float64
		want  telemetry.TrafficClass
	}{
		{"dev", 100, telemetry.TrafficWithTraffic},
		{"feature", 100, telemetry.TrafficWithTraffic},
		{"dev", 49, telemetry.TrafficLow},
		{"feature", 49, telemetry.TrafficLow},
		{"prod", 100, telemetry.TrafficLow},
		{"prod", 1500, telemetry.TrafficLow},
		{"prod", 3331, telemetry.TrafficWithTraffic},
	} {
		t.Run(fmt.Sprintf("%s/%v", tc.stage, tc.total), func(t *testing.T) {
			t.Parallel()
			r, err := strategy.Resolve(tc.stage, nil, strategy.Flags{Strategy: "gradual"})
			if err != nil {
				t.Fatal(err)
			}
			e := newEnv(t, false)
			now := e.clock.Now().Truncate(time.Minute)
			cw := &bucketCW{buckets: map[time.Time]float64{now.Add(-2 * time.Minute): tc.total}}
			if b := e.baselineWith(t, cw, r.Policy()); b.Traffic != tc.want {
				t.Fatalf("%+v, want %s", b, tc.want)
			}
		})
	}
}

// A direct release measures the traffic of the blue version best effort, only to decide whether the watch after 100% is
// kept: traffic is classified with the gradual lookback, and a read that fails leaves the class empty without failing the
// release or asking for a healthcheck.
func TestDirectBaselineClassifiesTrafficBestEffort(t *testing.T) {
	t.Parallel()
	direct := func() deployer.RolloutConfig {
		c := lookbackPolicy(30 * time.Second)
		c.TrafficLookback = 0 // direct has none: the classification uses its own
		return c
	}
	baseline := func(e *env, cw alias.Metrics, withHealth bool) (alias.Baseline, error) {
		c, err := alias.New(alias.Config{
			Engine: e.eng, Steps: e.store, PK: pk, OpID: opID, Lambda: e.lam, Invoker: e.lam, Metrics: cw, Clock: e.clock, Rollout: direct(),
		})
		if err != nil {
			t.Fatal(err)
		}
		p := e.params(withHealth)
		p.Strategy = deployer.RolloutStrategyDirect
		return c.Baseline(t.Context(), p)
	}
	buckets := func(e *env, v float64) *bucketCW {
		cw := &bucketCW{buckets: map[time.Time]float64{}}
		for i := 1; i <= 6; i++ {
			cw.buckets[e.clock.Now().Truncate(time.Minute).Add(-time.Duration(i)*time.Minute)] = v
		}
		return cw
	}

	e := newEnv(t, false)
	if b, err := baseline(e, buckets(e, 1200), true); err != nil || b.Traffic != telemetry.TrafficWithTraffic || b.WindowS != 300 {
		t.Fatalf("with traffic: %+v %v", b, err)
	}
	e = newEnv(t, false)
	if b, err := baseline(e, buckets(e, 0), false); err != nil || b.Traffic != telemetry.TrafficLow {
		t.Fatalf("no traffic and no healthcheck must not fail a direct release: %+v %v", b, err)
	}
	e = newEnv(t, false)
	if b, err := baseline(e, &errCW{}, true); err != nil || b.Traffic != "" || b.BlueVersion != e.blue {
		t.Fatalf("unreadable metrics: %+v %v", b, err)
	}
}

type errCW struct{ fakeCW }

func (*errCW) GetMetricStatistics(context.Context, *cloudwatch.GetMetricStatisticsInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	return nil, fmt.Errorf("throttled")
}
