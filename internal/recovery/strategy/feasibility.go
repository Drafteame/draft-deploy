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

// FirstDatapointMaxWait is the longest the FIRST stage of a progressive plan waits, counted from the move of that stage's alias,
// for the first datapoint of the new version of every function judged by metrics. A new ExecutedVersion series becomes visible
// later than an existing one (a real dev run saw its first datapoint about 65 s after the move, past the 45 s hold of the 5%
// stage, so a broken version was not seen until the 20% stage). It is a fixed constant, not configurable; a hold longer than
// it dominates (a configured hold is never shortened).
const FirstDatapointMaxWait = 90 * time.Second

// StrictDataGrace is how long a strict progressive plan waits, after the 100% move, for a function that had traffic before the
// deploy and whose new version has not shown one datapoint yet (Lambda publishes metrics 1 to 2 minutes late: p95 of a complete
// bucket is 64 s, so 180 s leaves margin). The wait ends as soon as the data arrives. At its end a function that is still
// silent fails closed (rolled_back.no_data); a function that had no traffic before is judged by the healthcheck and never waits.
const StrictDataGrace = 180 * time.Second

// StrictDefaultBake is the observation at 100% of a strict progressive plan when bakeSeconds is not set. The bake is the single hold
// after the 100%: it replaces the data grace (the same polls, the same cap), it does not add to it.
const StrictDefaultBake = 120 * time.Second

// Reference inputs of the classification of strict stages (DEV-930): the first stage percentage and the cap of the
// reference stage (10 percent with a 120 s hold). The classification does NOT follow the stages and holds of the plan that runs (the progressive
// plan has 5% and 45 s, below the 64 s ingestion latency, which would make the requirement infinite): it uses these fixed
// values for every strict plan, so rps_95 = 11.10 rps, that is 3331 invocations in a 300 s lookback and 1999 in 180 s.
const (
	ReferenceStagePct = 10
	ReferenceCap      = 120 * time.Second
)

// minFeasibleRPS is the lowest total rate (invocations per second of the blue version, before the split) at which the
// new version can gather minInvocations within the cap of a stage that sends stagePct percent of the traffic to it:
//
//	rps * stagePct/100 * (cap - ingestionP95) >= minInvocations
//
// It is +Inf when nothing can be gathered (no share, or the ingestion latency eats the whole cap). It is the mean-rate
// form of the condition; ReachableRPS95 is the 95%-probability one that the classification uses (docs/recovery/STRATEGIES.md).
func minFeasibleRPS(stagePct int, cap, ingestionP95 time.Duration, minInvocations float64) float64 {
	window := (cap - ingestionP95).Seconds()
	if stagePct <= 0 || window <= 0 {
		return math.Inf(1)
	}
	return minInvocations / (float64(stagePct) / 100 * window)
}

// feasibilityConfidence is the probability with which the NEW version must reach minInvocations within the cap for a
// function to be classified with traffic.
const feasibilityConfidence = 0.95

// poissonReach is the smallest mean m such that P(Poisson(m) >= k) >= confidence, i.e. P(Poisson(m) <= k-1) <= 1-confidence.
// The tail is monotonic in m, so it is found by bisection; the CDF is summed in log space so large k do not underflow.
func poissonReach(k int, confidence float64) float64 {
	if k <= 0 {
		return 0
	}
	below := func(m float64) float64 { // P(Poisson(m) <= k-1)
		lm := math.Log(m)
		sum := 0.0
		for i := 0; i < k; i++ {
			lg, _ := math.Lgamma(float64(i) + 1)
			sum += math.Exp(-m + float64(i)*lm - lg)
		}
		return sum
	}
	lo, hi := 0.0, float64(k)+10*math.Sqrt(float64(k))+20
	for range 200 {
		mid := (lo + hi) / 2
		if below(mid) > 1-confidence {
			lo = mid
		} else {
			hi = mid
		}
	}
	return hi
}

// ReachableRPS95 is rps_95: the lowest mean total rate (invocations per second of the blue version, before the split)
// at which the NEW version reaches minInvocations within the cap of a stage that sends stagePct percent of the traffic
// to it with 95% probability under Poisson arrivals. It is the smallest lambda such that
//
//	P(Poisson(lambda * stagePct/100 * (cap - ingestionP95)) >= ceil(minInvocations)) >= 0.95
//
// The usable seconds are whole-bucket granularity as in minFeasibleRPS: cap minus the bucket-complete ingestion latency.
// It is +Inf when nothing can be gathered (no share, or the latency eats the whole cap) and 0 when minInvocations is 0.
func ReachableRPS95(stagePct int, cap, ingestionP95 time.Duration, minInvocations float64) float64 {
	if minInvocations <= 0 {
		return 0
	}
	window := (cap - ingestionP95).Seconds()
	if stagePct <= 0 || window <= 0 {
		return math.Inf(1)
	}
	return poissonReach(int(math.Ceil(minInvocations)), feasibilityConfidence) / (float64(stagePct) / 100 * window)
}

// RequiredBlueInvocations is the minimum number of invocations the blue version must have gathered in the traffic
// lookback for a function to enter a gradual rollout: ceil(rps_95 * lookback seconds) for the FIRST stage of the plan
// (stagePct, with its hold as the cap and the bucket-complete ingestion latency), never below minInvocations. It is +Inf
// when the first stage can never gather minInvocations (the function is then always low traffic). Without a lookback
// (the classic path) it is minInvocations.
func RequiredBlueInvocations(stagePct int, cap, lookback time.Duration, minInvocations float64) float64 {
	if lookback <= 0 {
		return minInvocations
	}
	rps := ReachableRPS95(stagePct, cap, IngestionBucketCompleteP95, minInvocations)
	return math.Max(minInvocations, math.Ceil(rps*lookback.Seconds()))
}

// RequiredBlueInvocationsReference is the requirement of the classification of every strict plan: RequiredBlueInvocations
// with the fixed reference inputs (ReferenceStagePct, ReferenceCap), whatever the stages and the holds of the plan are.
func RequiredBlueInvocationsReference(lookback time.Duration, minInvocations float64) float64 {
	return RequiredBlueInvocations(ReferenceStagePct, ReferenceCap, lookback, minInvocations)
}
