package strategy

import (
	"math"
	"time"
)

// Measured CloudWatch ingestion of the metrics of the NEW version (ExecutedVersion), from the end of the alias move:
//   - first datapoint: p50 14 s, p95 18 s;
//   - a 1-minute bucket holding >= 50 invocations: p50 62 s, p95 64 s (a bucket is only complete about 60 s after its start).
//
// The invocations the early decision counts are those of complete buckets, so the latency to subtract from the cap is
// the bucket one, not the first-datapoint one.
const (
	IngestionFirstDatapointP95 = 18 * time.Second
	IngestionBucketCompleteP95 = 64 * time.Second
)

// minFeasibleRPS is the lowest total rate (invocations per second of the blue version, before the split) at which the
// new version can gather minInvocations within the cap of a stage that sends stagePct percent of the traffic to it:
//
//	rps * stagePct/100 * (cap - ingestionP95) >= minInvocations
//
// It is +Inf when nothing can be gathered (no share, or the ingestion latency eats the whole cap). Pure and not used
// by the classification: it documents the feasibility condition (see docs/recovery/STRATEGIES.md, KNOWN LIMITATION).
func minFeasibleRPS(stagePct int, cap, ingestionP95 time.Duration, minInvocations float64) float64 {
	window := (cap - ingestionP95).Seconds()
	if stagePct <= 0 || window <= 0 {
		return math.Inf(1)
	}
	return minInvocations / (float64(stagePct) / 100 * window)
}
