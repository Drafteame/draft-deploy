package run

import (
	"fmt"
	"maps"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit/sim"
)

// profileMethods are the Lambda calls the deploy makes (the fake counts them by name).
var profileMethods = []string{
	"GetFunction", "GetAlias", "ListVersionsByFunction", "GetFunctionConcurrency", "GetProvisionedConcurrencyConfig",
	"GetFunctionEventInvokeConfig", "ListTags", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion",
	"UpdateAlias", "CreateAlias", "DeleteFunction", "ListAliases", "GetPolicy", "AddPermission", "ListEventSourceMappings",
	"TagResource", "PutFunctionConcurrency",
}

// TestRateLimitProfile measures how many Lambda calls a recoverable deploy makes
// per function (code-only change, direct and canary) and compares them with the
// profile the rate limiter simulation uses (ratelimit/sim.MeasuredProfile, the
// numbers of docs/recovery/RATE-LIMIT.md). The calls scale linearly with the
// number of functions. If this test fails, the executor made more or fewer calls
// than the simulation assumes: update sim.MeasuredProfile and rerun the simulation
// (go test -v -run TestReleaseTable ./internal/recovery/ratelimit/sim) before
// trusting the limiter numbers.
func TestRateLimitProfile(t *testing.T) {
	for _, strat := range []deployer.RolloutStrategy{deployer.RolloutStrategyDirect, deployer.RolloutStrategyCanary} {
		for _, n := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s/%d functions", strat, n), func(t *testing.T) {
				e := newEnv(t)
				var fns []pkgFn
				for i := range n {
					k := fmt.Sprintf("f%d", i)
					e.serverlessFn(k, "code-"+k)
				}
				e.seedService()
				for i := range n {
					k := fmt.Sprintf("f%d", i)
					fns = append(fns, pkgFn{key: k, code: "code2-" + k})
				}
				in := e.execInput(e.uploadPkg(i64(1), fns...), "x1")
				in.Strategy = strat
				in.Rollout.Steps = []int{100}
				if strat == deployer.RolloutStrategyCanary {
					in.Rollout.Steps = []int{10, 100}
				}
				before := map[string]int{}
				for _, m := range profileMethods {
					before[m] = e.lam.CallCount(m)
				}
				if _, res, err := execute(t, e, in); err != nil || res.Status != "SUCCEEDED" {
					t.Fatalf("deploy: %v %+v", err, res)
				}
				got := map[string]int{}
				for _, m := range profileMethods {
					if d := e.lam.CallCount(m) - before[m]; d > 0 {
						got[m] = d
					}
				}
				want := map[string]int{}
				for op, c := range sim.MeasuredProfile(sim.Strategy(strat)) {
					want[op] = c * n
				}
				if !maps.Equal(got, want) {
					t.Fatalf("calls per deploy = %v, sim.MeasuredProfile x %d = %v", got, n, want)
				}
			})
		}
	}
}
