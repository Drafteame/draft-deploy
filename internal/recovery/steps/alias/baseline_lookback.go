package alias

import (
	"context"
	"errors"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// directTrafficLookback is the lookback of the traffic classification of a direct release: the one of a gradual one.
const directTrafficLookback = strategy.DefaultTrafficLookback

// trafficEndDelay is how far before now the lookback of the traffic classification ends: the ingestion delay of the
// CloudWatch metrics of the blue version. It is part of the read, nothing waits for it.
const trafficEndDelay = 60 * time.Second

// baselineMetrics reads what Baseline classifies the traffic of the blue version with. With a TrafficLookback (the
// recoverable gradual) it is the Invocations Sum, period 60, over the last lookback ending trafficEndDelay
// ago: the total over the lookback and the number of datapoints, independent of the evaluation window and of how
// the 1-minute buckets align with it. Without one (the classic path, direct) it is the evaluation window as always.
// window is the span the answer covers (persisted as Baseline.WindowS).
func (c *Controller) baselineMetrics(ctx context.Context, function, alias, version string) (m metrics, window time.Duration, err error) {
	lookback := c.cfg.Rollout.TrafficLookback
	if lookback <= 0 {
		m, err = c.metrics(ctx, function, alias, version)
		return m, c.cfg.Rollout.EvaluationWindow, err
	}
	end := c.now().UTC().Add(-trafficEndDelay)
	out, err := c.cfg.Metrics.GetMetricStatistics(ctx, metricQuery("Invocations", metricDimensions(function, alias, version), end.Add(-lookback), end, 60))
	if err != nil {
		return metrics{}, lookback, errors.Join(errors.New("reading Lambda Invocations"), err)
	}
	for _, dp := range out.Datapoints {
		if dp.Sum != nil {
			m.Invocations += *dp.Sum
		}
	}
	m.Datapoints = len(out.Datapoints)
	return m, lookback, nil
}

// directTraffic classifies the traffic of the blue version for a direct release, so that the watch after 100% is kept
// only when there is traffic to watch. It is best effort: nothing in a direct release depends on it, so a missing
// CloudWatch client or a failed read leaves the class empty ("not measured") and never fails the deploy, and a low
// class does not require a healthcheck.
func (c *Controller) directTraffic(ctx context.Context, b Baseline, p Params, version string) Baseline {
	end := c.now().UTC().Add(-trafficEndDelay)
	out, err := c.cfg.Metrics.GetMetricStatistics(ctx, metricQuery("Invocations", metricDimensions(p.Function, p.Alias, version), end.Add(-directTrafficLookback), end, 60))
	if err != nil {
		b.TrafficReason = TrafficReasonReadFailed
		return b
	}
	var m metrics
	for _, dp := range out.Datapoints {
		if dp.Sum != nil {
			m.Invocations += *dp.Sum
		}
	}
	m.Datapoints = len(out.Datapoints)
	b.Traffic = telemetry.TrafficClass(strategy.ClassifyTraffic(m.Datapoints, m.Invocations, c.cfg.Rollout.MinInvocations))
	b.Invocations = int64(m.Invocations)
	b.WindowS = int64(directTrafficLookback / time.Second)
	return b
}
