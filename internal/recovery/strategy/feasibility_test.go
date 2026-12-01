package strategy

import (
	"fmt"
	"math"
	"testing"
	"time"
)

// Pins the arithmetic of the feasibility condition rps * pct * (cap - ingestionP95) >= minInvocations for the prod
// defaults (minInvocations 50): canary [10] with a 120 s cap and gradual [10,50] with 180 s holds.
func TestMinFeasibleRPSTable(t *testing.T) {
	cases := []struct {
		name string
		pct  int
		cap  time.Duration
		ing  time.Duration
		want float64
	}{
		{"canary 10% 120s, first datapoint 18s", 10, 120 * time.Second, IngestionFirstDatapointP95, 50 / (0.1 * 102)},
		{"canary 10% 120s, bucket complete 64s", 10, 120 * time.Second, IngestionBucketCompleteP95, 50 / (0.1 * 56)},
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
