package strategy

import (
	"fmt"
	"math"
	"testing"
	"time"
)

// Pins the arithmetic of the feasibility condition rps * pct * (cap - ingestionP95) >= minInvocations for the prod
// defaults (minInvocations 50): a 10% stage with a 120 s cap (the reference of the classification) and gradual [10,50] with 180 s holds.
func TestMinFeasibleRPSTable(t *testing.T) {
	cases := []struct {
		name string
		pct  int
		cap  time.Duration
		ing  time.Duration
		want float64
	}{
		{"10% 120s, first datapoint 18s", 10, 120 * time.Second, IngestionFirstDatapointP95, 50 / (0.1 * 102)},
		{"10% 120s, bucket complete 64s", 10, 120 * time.Second, IngestionBucketCompleteP95, 50 / (0.1 * 56)},
		{"gradual 10% 180s, first datapoint 18s", 10, 180 * time.Second, IngestionFirstDatapointP95, 50 / (0.1 * 162)},
		{"gradual 10% 180s, bucket complete 64s", 10, 180 * time.Second, IngestionBucketCompleteP95, 50 / (0.1 * 116)},
		{"gradual 50% 180s, first datapoint 18s", 50, 180 * time.Second, IngestionFirstDatapointP95, 50 / (0.5 * 162)},
		{"gradual 50% 180s, bucket complete 64s", 50, 180 * time.Second, IngestionBucketCompleteP95, 50 / (0.5 * 116)},
	}
	for _, c := range cases {
		if got := minFeasibleRPS(c.pct, c.cap, c.ing, 50); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s: %.4f rps, want %.4f", c.name, got, c.want)
		}
	}
	// Rounded values quoted in docs/recovery/STRATEGIES.md.
	for _, c := range []struct {
		pct  int
		cap  time.Duration
		ing  time.Duration
		want string
	}{
		{10, 120 * time.Second, IngestionFirstDatapointP95, "4.90"},
		{10, 120 * time.Second, IngestionBucketCompleteP95, "8.93"},
		{10, 180 * time.Second, IngestionBucketCompleteP95, "4.31"},
		{50, 180 * time.Second, IngestionBucketCompleteP95, "0.86"},
	} {
		if got := fmt.Sprintf("%.2f", minFeasibleRPS(c.pct, c.cap, c.ing, 50)); got != c.want {
			t.Errorf("%d%% %s %s: %s, want %s", c.pct, c.cap, c.ing, got, c.want)
		}
	}
}

func TestMinFeasibleRPSUnreachable(t *testing.T) {
	for _, c := range []struct {
		pct      int
		cap, ing time.Duration
	}{
		{0, 120 * time.Second, 0},
		{10, 60 * time.Second, 64 * time.Second},
		{10, 64 * time.Second, 64 * time.Second},
	} {
		if got := minFeasibleRPS(c.pct, c.cap, c.ing, 50); !math.IsInf(got, 1) {
			t.Errorf("%+v: %v, want +Inf", c, got)
		}
	}
}

// Thresholds of the classification for the prod defaults (minInvocations 50, lookback 300 s and the 180 s minimum): the
// blue rate (rps_95) and the invocations per lookback below which a function is low traffic.
func TestRequiredBlueInvocationsTable(t *testing.T) {
	for _, c := range []struct {
		name   string
		pct    int
		cap    time.Duration
		rps    string
		req300 float64
		req180 float64
	}{
		{"reference 10% 120 s", 10, 120 * time.Second, "11.10", 3331, 1999},
		{"gradual [10,50] first stage 10% 180 s", 10, 180 * time.Second, "5.36", 1608, 965},
		{"gradual 50% stage 180 s", 50, 180 * time.Second, "1.07", 322, 193},
	} {
		if got := fmt.Sprintf("%.2f", ReachableRPS95(c.pct, c.cap, IngestionBucketCompleteP95, 50)); got != c.rps {
			t.Errorf("%s: rps_95 %s, want %s", c.name, got, c.rps)
		}
		if got := RequiredBlueInvocations(c.pct, c.cap, 300*time.Second, 50); got != c.req300 {
			t.Errorf("%s: %v per 300 s, want %v", c.name, got, c.req300)
		}
		if got := RequiredBlueInvocations(c.pct, c.cap, 180*time.Second, 50); got != c.req180 {
			t.Errorf("%s: %v per 180 s, want %v", c.name, got, c.req180)
		}
	}
}

// rps_95 is the smallest rate whose Poisson mean reaches minInvocations with 95% probability: at it the probability is
// at least 0.95, and a hair below it is not. The mean for 50 is about 62.17.
func TestReachableRPS95IsTheSmallestRateAtNinetyFivePercent(t *testing.T) {
	cdfBelow := func(m float64, k int) float64 { // P(Poisson(m) <= k-1)
		sum := 0.0
		for i := 0; i < k; i++ {
			lg, _ := math.Lgamma(float64(i) + 1)
			sum += math.Exp(-m + float64(i)*math.Log(m) - lg)
		}
		return sum
	}
	for _, k := range []int{1, 5, 50, 500} {
		m := poissonReach(k, 0.95)
		if p := 1 - cdfBelow(m, k); p < 0.95-1e-9 {
			t.Errorf("k=%d: P(reach)=%.6f at the mean %.4f", k, p, m)
		}
		if p := 1 - cdfBelow(m*(1-1e-6), k); p >= 0.95 {
			t.Errorf("k=%d: %.4f is not the smallest mean", k, m)
		}
	}
	if m := poissonReach(50, 0.95); math.Abs(m-62.17) > 0.01 {
		t.Errorf("mean for 50: %.4f", m)
	}
}

func TestRequiredBlueInvocationsEdges(t *testing.T) {
	if got := RequiredBlueInvocations(10, 120*time.Second, 300*time.Second, 0); got != 0 {
		t.Errorf("minInvocations 0: %v", got)
	}
	if got := RequiredBlueInvocations(10, 120*time.Second, 0, 50); got != 50 {
		t.Errorf("no lookback: %v", got)
	}
	// without a lookback the requirement is minInvocations even when the stage could never gather them
	if got := RequiredBlueInvocations(10, 60*time.Second, 0, 50); got != 50 {
		t.Errorf("no lookback, unreachable stage: %v, want 50", got)
	}
	for _, cap := range []time.Duration{60 * time.Second, 64 * time.Second} {
		if got := RequiredBlueInvocations(10, cap, 300*time.Second, 50); !math.IsInf(got, 1) {
			t.Errorf("cap %s: %v, want +Inf", cap, got)
		}
	}
}

// The classification does not follow the plan that runs: the progressive plan (5%, 45 s holds, below the 64 s ingestion
// latency, so a rate derived from it would be infinite) and the 10% / 120 s reference classify with the same fixed reference.
func TestRequiredBlueInvocationsReferenceIsIndependentOfThePlan(t *testing.T) {
	if got := RequiredBlueInvocationsReference(300*time.Second, 50); got != 3331 {
		t.Errorf("300 s: %v, want 3331", got)
	}
	if got := RequiredBlueInvocationsReference(180*time.Second, 50); got != 1999 {
		t.Errorf("180 s: %v, want 1999", got)
	}
	if got := fmt.Sprintf("%.2f", ReachableRPS95(ReferenceStagePct, ReferenceCap, IngestionBucketCompleteP95, 50)); got != "11.10" {
		t.Errorf("rps_95 %s", got)
	}
	// What the plan's own first stage would give: infinite, which is why it is not used.
	if got := RequiredBlueInvocations(5, 45*time.Second, 300*time.Second, 50); !math.IsInf(got, 1) {
		t.Errorf("5%% / 45 s: %v, want +Inf", got)
	}
	if got := RequiredBlueInvocationsReference(300*time.Second, 0); got != 0 {
		t.Errorf("minInvocations 0: %v", got)
	}
}
