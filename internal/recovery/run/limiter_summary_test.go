package run

import (
	"fmt"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// The limiter summary of a deploy matches the injected faults exactly, per API: every call the fake saw,
// the first n of each operation throttled, the reads sent again by the decorator (n retries) and the writes
// sent again by the engine above it (a new call each, no retry of the decorator), and the time waited equal
// to what the injected clock slept (the pacing and the backoff of the decorator share it).
func TestLimiterSummaryMatchesTheInjectedFaults(t *testing.T) {
	const functions = 3
	for _, n := range []int{0, 3, 11} {
		t.Run(fmt.Sprintf("first %d calls of each operation", n), func(t *testing.T) {
			e, in, d := serviceFor(t, false, functions, 1)
			d, _, lim, clk := e.retryingClientsWith(t, d)
			throttleFirst(e.lam, n)
			before := map[string]int{} // what the fixture did to the fake before the deploy, through no decorator
			for _, op := range throttledOps {
				before[op] = e.lam.CallCount(op)
			}
			rep, err := Deploy(t.Context(), d, in)
			if err != nil || rep.Result != string(model.OpSucceeded) {
				t.Fatalf("deploy: %v %+v", err, rep)
			}
			reads := map[string]bool{"GetFunction": true, "GetAlias": true, "ListVersionsByFunction": true,
				"GetFunctionConcurrency": true, "GetProvisionedConcurrencyConfig": true, "GetFunctionEventInvokeConfig": true, "ListTags": true}
			var waited time.Duration
			seen := 0
			for _, s := range lim.OpStats() {
				waited += s.Waited
				calls := int64(e.lam.CallCount(s.Op) - before[s.Op])
				// The fixture reads GetFunction on the fake through a client that is not the decorator too
				// (the build of the deploy), so for that one the decorator saw at most what the fake did.
				if s.Calls != calls && !(s.Op == "GetFunction" && s.Calls < calls) {
					t.Errorf("%s: calls=%d, the fake saw %d", s.Op, s.Calls, calls)
				}
				wantThrottled := int64(min(n, int(calls)))
				if s.Throttled != wantThrottled {
					t.Errorf("%s: throttled=%d, want %d", s.Op, s.Throttled, wantThrottled)
				}
				wantRetries := int64(0)
				if reads[s.Op] {
					wantRetries = wantThrottled
				}
				if s.Retries != wantRetries {
					t.Errorf("%s: retries=%d, want %d", s.Op, s.Retries, wantRetries)
				}
				seen++
			}
			if seen == 0 {
				t.Fatal("the summary is empty")
			}
			var slept time.Duration
			for _, d := range clk.slept() {
				slept += d
			}
			if waited != slept {
				t.Errorf("waited %s in total, the clock slept %s", waited, slept)
			}
			if n > 0 && waited == 0 {
				t.Error("throttled run waited nothing")
			}
			for _, l := range lim.Summary() {
				t.Log(l)
			}
		})
	}
}
