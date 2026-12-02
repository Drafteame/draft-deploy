package alias

import (
	"context"
	"errors"
	"time"
)

// trafficEndDelay is how far before now the lookback of the traffic classification ends: the ingestion delay of the
// CloudWatch metrics of the blue version. It is part of the read, nothing waits for it.
const trafficEndDelay = 60 * time.Second

// baselineMetrics reads what Baseline classifies the traffic of the blue version with. With a TrafficLookback (the
// recoverable canary and gradual) it is the Invocations Sum, period 60, over the last lookback ending trafficEndDelay
// ago: the total over the lookback and the number of datapoints, independent of the canary's evaluation window and of how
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
