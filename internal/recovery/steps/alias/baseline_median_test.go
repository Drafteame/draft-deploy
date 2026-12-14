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
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// steadyCW is CloudWatch for a blue version with a steady rate that stopped at `cut`: every 1-minute bucket carries rps x the
// seconds of it before the cut. Datapoints carry their Timestamp (the minute they start), as the real ones do. `leak` adds
// datapoints OUTSIDE the range asked for (the minute that is still filling) to prove they are not part of the classification.
type steadyCW struct {
	fakeCW
	rps   float64
	cut   time.Time
	leak  map[time.Time]float64
	reads []*cloudwatch.GetMetricStatisticsInput
}

func (s *steadyCW) GetMetricStatistics(_ context.Context, in *cloudwatch.GetMetricStatisticsInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	s.reads = append(s.reads, in)
	out := &cloudwatch.GetMetricStatisticsOutput{}
	if aws.ToString(in.MetricName) != "Invocations" {
		return out, nil
	}
	start, end := aws.ToTime(in.StartTime).Truncate(time.Minute), aws.ToTime(in.EndTime)
	for m := start; m.Before(end); m = m.Add(time.Minute) {
		if secs := earlier(m.Add(time.Minute), s.cut).Sub(m).Seconds(); secs > 0 {
			out.Datapoints = append(out.Datapoints, cwtypes.Datapoint{Timestamp: aws.Time(m), Sum: aws.Float64(s.rps * secs)})
		}
	}
	for m, v := range s.leak {
		out.Datapoints = append(out.Datapoints, cwtypes.Datapoint{Timestamp: aws.Time(m), Sum: aws.Float64(v)})
	}
	return out, nil
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func strictPolicy() deployer.RolloutConfig {
	p := lookbackPolicy(60 * time.Second)
	p.Steps, p.Interval, p.Strict = []int{10, 100}, 120*time.Second, true
	return p
}

// slotsAtTheBar counts the 5 complete minutes ending at the last bucket CloudWatch has finished ingesting (one that starts at
// most IngestionBucketCompleteP95 before now) whose invocations reach the per-minute requirement. The class is with_traffic
// exactly when that is a majority of them (the median).
func slotsAtTheBar(now, cut time.Time, rps, perSlot float64) int {
	last := now.Add(-strategy.IngestionBucketCompleteP95).Truncate(time.Minute)
	n := 0
	for i := 4; i >= 0; i-- {
		m := last.Add(-time.Duration(i) * time.Minute)
		if earlier(m.Add(time.Minute), cut).Sub(m).Seconds()*rps >= perSlot {
			n++
		}
	}
	return n
}

// The classification is the MEDIAN of the last 5 complete minutes, so how long ago the traffic stopped only matters once fewer
// than 3 of those minutes carry it. 12 req/s (720 a minute) is above the strict bar (3331 in 5 min = 666.2 a minute) and 11
// req/s (660) is below it: each keeps its class whatever the cut is, up to the point where the traffic left the slots.
func TestBaselineTrafficIsTheMedianOfTheCompleteMinutes(t *testing.T) {
	t.Parallel()
	perSlot := 3331.0 / 5
	for _, offset := range []time.Duration{0, 10 * time.Second, 31 * time.Second, 59 * time.Second} { // where in the minute the read is
		for _, rps := range []float64{11, 12} {
			for _, cutS := range []int{0, 30, 60, 82, 95, 120, 150, 200, 240, 300, 400} {
				t.Run(fmt.Sprintf("%.0frps_cut%ds_at+%s", rps, cutS, offset), func(t *testing.T) {
					e := newEnv(t, false)
					e.clock.now = e.clock.now.Truncate(time.Minute).Add(offset)
					now := e.clock.Now()
					cw := &steadyCW{rps: rps, cut: now.Add(-time.Duration(cutS) * time.Second)}
					b := e.baselineWith(t, cw, strictPolicy())
					want := telemetry.TrafficLow
					if slotsAtTheBar(now, cw.cut, rps, perSlot) >= 3 {
						want = telemetry.TrafficWithTraffic
					}
					if b.Traffic != want {
						t.Fatalf("class %q, want %q (rate %.2f req/s, needs %.2f)", b.Traffic, want, b.TrafficRateRPS, b.TrafficRequiredRPS)
					}
					if rps == 11 && b.Traffic != telemetry.TrafficLow {
						t.Fatalf("11 req/s is below the bar and must always be low, got %q", b.Traffic)
					}
				})
			}
		}
	}
}

// Steady 12 req/s whose traffic stopped less than 2 minutes before the read is with_traffic for every alignment of the read: the
// flip of the old total rule (3331 over a window that ended 60 s before the read) around a cut of 82 s is gone.
func TestBaselineTrafficDoesNotFlipWithTheCut(t *testing.T) {
	t.Parallel()
	for _, offset := range []time.Duration{0, 10 * time.Second, 31 * time.Second, 59 * time.Second} {
		for cutS := 0; cutS <= 120; cutS += 5 {
			e := newEnv(t, false)
			e.clock.now = e.clock.now.Truncate(time.Minute).Add(offset)
			cw := &steadyCW{rps: 12, cut: e.clock.Now().Add(-time.Duration(cutS) * time.Second)}
			if b := e.baselineWith(t, cw, strictPolicy()); b.Traffic != telemetry.TrafficWithTraffic {
				t.Fatalf("alignment +%s, cut %d s: %q, want with_traffic (rate %.2f req/s)", offset, cutS, b.Traffic, b.TrafficRateRPS)
			}
		}
	}
}

// The minute that is still filling (and the one that starts within IngestionBucketCompleteP95 of now) is never read: the query ends
// at the last complete bucket, and a datapoint outside the slots does not change the class or the invocations quoted.
func TestBaselineTrafficIgnoresTheIncompleteNewestBucket(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.clock.now = e.clock.now.Truncate(time.Minute).Add(30 * time.Second)
	now := e.clock.Now()
	last := now.Add(-strategy.IngestionBucketCompleteP95).Truncate(time.Minute)
	cw := &steadyCW{rps: 12, cut: now}
	clean := e.baselineWith(t, cw, strictPolicy())
	if end := aws.ToTime(cw.reads[0].EndTime); end.After(last.Add(time.Minute)) {
		t.Fatalf("the read ends at %s, after the last complete bucket (%s)", end, last.Add(time.Minute))
	}
	// A partial sum of the newest buckets (the ones still being ingested) leaks into the answer: a tiny, then a huge one.
	for _, v := range []float64{5, 1e9} {
		e2 := newEnv(t, false)
		e2.clock.now = e.clock.now
		cw2 := &steadyCW{rps: 12, cut: now, leak: map[time.Time]float64{last.Add(time.Minute): v, now.Truncate(time.Minute): v}}
		b := e2.baselineWith(t, cw2, strictPolicy())
		if b.Traffic != clean.Traffic || b.Invocations != clean.Invocations {
			t.Fatalf("a leaked partial bucket of %v changed the answer: %+v, want %+v", v, b, clean)
		}
	}
}

// A datapoint without a Timestamp (the fakes of the other tests) cannot be placed in a minute: it keeps the old rule, the total
// against the requirement.
func TestBaselineTrafficWithoutTimestampsKeepsTheTotalRule(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		total float64
		want  telemetry.TrafficClass
	}{{3330, telemetry.TrafficLow}, {3331, telemetry.TrafficWithTraffic}} {
		e := newEnv(t, false)
		now := e.clock.Now().Truncate(time.Minute)
		cw := &bucketCW{buckets: map[time.Time]float64{now.Add(-2 * time.Minute): tc.total}}
		if b := e.baselineWith(t, cw, strictPolicy()); b.Traffic != tc.want || b.Invocations != int64(tc.total) {
			t.Fatalf("total %.0f: %+v, want %q", tc.total, b, tc.want)
		}
	}
}

// The Baseline span says how close to the bar the traffic was: the rate measured (the median minute) and the rate required.
func TestBaselineSpanCarriesTheTrafficRates(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.clock.now = e.clock.now.Truncate(time.Minute).Add(10 * time.Second)
	cw := &steadyCW{rps: 12, cut: e.clock.Now()}
	c, err := alias.New(alias.Config{Engine: e.eng, Steps: e.store, PK: pk, OpID: opID, Lambda: e.lam, Invoker: e.lam, Metrics: cw, Clock: e.clock, Rollout: strictPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := c.Baseline(ctx, e.params(true)); err != nil {
		t.Fatal(err)
	}
	base := validations(rec)[0]
	base.RequireAttr(t, "validation.traffic_class", "with_traffic")
	base.RequireAttr(t, "validation.traffic_rate_rps", 12.0)
	want := strategy.RequiredBlueInvocationsReference(300*time.Second, deployer.DefaultRolloutConfig().MinInvocations) / 300
	base.RequireAttr(t, "validation.traffic_required_rps", want)
}
