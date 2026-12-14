package alias

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// directTrafficLookback is the lookback of the traffic classification of a direct release: the one of a gradual one.
const directTrafficLookback = strategy.DefaultTrafficLookback

// trafficRead is what the traffic classification of the blue version measured.
type trafficRead struct {
	// Sum is the invocations of the slots read: Baseline.Invocations, the number rolled_back.no_data quotes.
	Sum float64
	// Effective is what is compared with the requirement: the median slot times the number of slots, so it is the total of a
	// steady traffic and does not move with one slot (a cut, a lull, a slot still being ingested). A read with no timestamps
	// (the classic path, the fakes) has nothing to take a median of: its Effective is its Sum.
	Effective  float64
	Datapoints int
	// RateRPS is the rate Effective stands for, in requests per second.
	RateRPS float64
}

// readTraffic reads the Invocations of the blue version for the classification: the `lookback` as whole minutes that are COMPLETE,
// i.e. the slots that end at the last bucket CloudWatch has finished ingesting (one that starts at most
// strategy.IngestionBucketCompleteP95 ago, the completeness the strict reads count). The partial minute of "now" and the one
// still being ingested are never read, so how long ago the traffic stopped does not matter inside the slots; a slot with no
// datapoint counts zero. Datapoints without a Timestamp are summed as a whole (see trafficRead.Effective).
func (c *Controller) readTraffic(ctx context.Context, function, alias, version string, lookback time.Duration) (trafficRead, error) {
	slots := max(int(lookback/time.Minute), 1)
	last := c.now().UTC().Add(-strategy.IngestionBucketCompleteP95).Truncate(time.Minute) // start of the last complete bucket
	first := last.Add(-time.Duration(slots-1) * time.Minute)
	end := last.Add(time.Minute)
	out, err := c.cfg.Metrics.GetMetricStatistics(ctx, metricQuery("Invocations", metricDimensions(function, alias, version), first, end, 60))
	if err != nil {
		return trafficRead{}, errors.Join(errors.New("reading Lambda Invocations"), err)
	}
	sums, untimed := make([]float64, slots), false
	var r trafficRead
	for _, dp := range out.Datapoints {
		if dp.Sum == nil {
			continue
		}
		if dp.Timestamp == nil {
			untimed = true
			r.Sum += *dp.Sum
			r.Datapoints++
			continue
		}
		slot := int(dp.Timestamp.UTC().Truncate(time.Minute).Sub(first) / time.Minute)
		if slot < 0 || slot >= slots { // outside the complete slots: not part of the classification
			continue
		}
		sums[slot] += *dp.Sum
		r.Sum += *dp.Sum
		r.Datapoints++
	}
	if untimed {
		r.Effective = r.Sum
	} else {
		r.Effective = median(sums) * float64(slots)
	}
	r.RateRPS = r.Effective / (time.Duration(slots) * time.Minute).Seconds()
	return r, nil
}

// median of the values (the mean of the two in the middle when there is an even number of them).
func median(v []float64) float64 {
	s := slices.Sorted(slices.Values(v))
	if n := len(s); n%2 == 1 {
		return s[n/2]
	} else if n > 0 {
		return (s[n/2-1] + s[n/2]) / 2
	}
	return 0
}

// classifyTraffic applies strategy.ClassifyTraffic to a read, and says the numbers behind the class (for the span).
func classifyTraffic(r trafficRead, required float64, lookback time.Duration) (class telemetry.TrafficClass, requiredRPS float64) {
	return telemetry.TrafficClass(strategy.ClassifyTraffic(r.Datapoints, r.Effective, required)), required / lookback.Seconds()
}

// baselineTraffic classifies the traffic of the blue version of a gradual rollout: from the complete minutes of the traffic
// lookback; without a lookback (the classic path) from the evaluation window as always. window is the span the answer covers
// (persisted as Baseline.WindowS).
func (c *Controller) baselineTraffic(ctx context.Context, b Baseline, function, alias, version string, required float64) (Baseline, error) {
	lookback := c.cfg.Rollout.TrafficLookback
	var r trafficRead
	if lookback <= 0 {
		m, err := c.metrics(ctx, function, alias, version)
		if err != nil {
			return b, err
		}
		lookback = c.cfg.Rollout.EvaluationWindow
		r = trafficRead{Sum: m.Invocations, Effective: m.Invocations, Datapoints: m.Datapoints, RateRPS: m.Invocations / lookback.Seconds()}
	} else {
		var err error
		if r, err = c.readTraffic(ctx, function, alias, version, lookback); err != nil {
			return b, err
		}
	}
	b.Traffic, b.TrafficRequiredRPS = classifyTraffic(r, required, lookback)
	b.TrafficRateRPS = r.RateRPS
	b.Invocations = int64(r.Sum)
	b.WindowS = int64(lookback / time.Second)
	return b, nil
}

// directTraffic classifies the traffic of the blue version for a direct release, so that the watch after 100% is kept
// only when there is traffic to watch. It is best effort: nothing in a direct release depends on it, so a missing
// CloudWatch client or a failed read leaves the class empty ("not measured") and never fails the deploy, and a low
// class does not require a healthcheck.
func (c *Controller) directTraffic(ctx context.Context, b Baseline, p Params, version string) Baseline {
	r, err := c.readTraffic(ctx, p.Function, p.Alias, version, directTrafficLookback)
	if err != nil {
		b.TrafficReason = TrafficReasonReadFailed
		return b
	}
	b.Traffic, b.TrafficRequiredRPS = classifyTraffic(r, c.cfg.Rollout.MinInvocations, directTrafficLookback)
	b.TrafficRateRPS = r.RateRPS
	b.Invocations = int64(r.Sum)
	b.WindowS = int64(directTrafficLookback / time.Second)
	return b
}
