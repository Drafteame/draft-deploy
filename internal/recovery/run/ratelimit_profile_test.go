package run

import (
	"context"
	"fmt"
	"maps"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit/sim"
	"github.com/Drafteame/draft-deploy/internal/recovery/readcache"
)

// maxControlCallsPerFunction is the owner's budget of control plane calls per function (docs/recovery/RATE-LIMIT.md). It was 12.6
// (parity with the legacy deployer of main) until the 5-stage progressive plan of the strict stages, which needs 14 because it moves
// the alias five times; TestProgressiveCallProfile pins the plan at exactly this value.
const maxControlCallsPerFunction = 14.0

// profileDeps is the deps of a profile run: the observation reads through the SAME client and
// the same per-deploy read cache as the steps, as in production (the default test deps observe
// through the raw fake, which would hide the sharing).
func profileDeps(e *env) Deps { return profileDepsWrapped(e, nil) }

// profileDepsWrapped is profileDeps with wrap around the Lambda client of both the steps and the observation.
func profileDepsWrapped(e *env, wrap func(awsapi.Lambda) awsapi.Lambda) Deps {
	d := e.execDeps()
	if wrap != nil {
		d.Clients.Lambda = wrap(d.Clients.Lambda)
	}
	d.ReadCache = readcache.New()
	steps := d.Clients.Lambda
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		return e.observeOn(ctx, d.ReadCache.ReadLambda(steps.(awsapi.LambdaReader)), aliasName, targets)
	}
	return d
}

// profileMethods are the Lambda calls the deploy makes (the fake counts them by name).
var profileMethods = []string{
	"GetFunction", "GetAlias", "ListVersionsByFunction", "GetFunctionConcurrency", "GetProvisionedConcurrencyConfig",
	"GetFunctionEventInvokeConfig", "ListTags", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion",
	"UpdateAlias", "CreateAlias", "DeleteFunction", "ListAliases", "GetPolicy", "AddPermission", "ListEventSourceMappings",
	"TagResource", "PutFunctionConcurrency",
}

// TestRateLimitProfile measures how many Lambda calls a recoverable deploy makes
// per function (code-only change, direct and the 5-stage progressive plan) and compares them with the
// profile the rate limiter simulation uses (ratelimit/sim.MeasuredProfile, the
// numbers of docs/recovery/RATE-LIMIT.md). The calls scale linearly with the
// number of functions. If this test fails, the executor made more or fewer calls
// than the simulation assumes: update sim.MeasuredProfile and rerun the simulation
// (go test -v -run TestReleaseTable ./internal/recovery/ratelimit/sim) before
// trusting the limiter numbers.
func TestRateLimitProfile(t *testing.T) {
	for _, sc := range []struct {
		strat deployer.RolloutStrategy
		sim   sim.Strategy
		steps []int
	}{
		{deployer.RolloutStrategyDirect, sim.Direct, []int{100}},
		{deployer.RolloutStrategyGradual, sim.Progressive, []int{5, 20, 50, 75, 100}},
	} {
		for _, n := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s/%d functions", sc.sim, n), func(t *testing.T) {
				e := newEnv(t)
				e.realSHA = true // the observation and the steps see the same code hashes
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
				in.Strategy = sc.strat
				in.Rollout.Steps = sc.steps
				before := map[string]int{}
				for _, m := range profileMethods {
					before[m] = e.lam.CallCount(m)
				}
				s, err := Run(t.Context(), profileDeps(e), in)
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				t.Cleanup(func() { s.Finish(nil) })
				if res, err := s.Execute(); err != nil || res.Status != "SUCCEEDED" {
					t.Fatalf("deploy: %v %+v", err, res)
				}
				got := map[string]int{}
				for _, m := range profileMethods {
					if d := e.lam.CallCount(m) - before[m]; d > 0 {
						got[m] = d
					}
				}
				want := map[string]int{}
				for op, c := range sim.MeasuredProfile(sc.sim) {
					want[op] = c * n
				}
				for op, c := range sim.MeasuredPerDeploy() {
					want[op] += c // once per deploy, not per function
				}
				if !maps.Equal(got, want) {
					t.Fatalf("calls per deploy = %v, sim.MeasuredProfile x %d = %v", got, n, want)
				}
				// The budget: control plane calls per function (GetFunction and GetPolicy have
				// their own buckets and do not count; what a deploy makes once, ListTags, is not per function).
				control := 0
				for op, c := range got {
					if ratelimit.ClassOf(op) == ratelimit.ClassControl {
						control += c - sim.MeasuredPerDeploy()[op]
					}
				}
				if per := float64(control) / float64(n); per > maxControlCallsPerFunction {
					t.Fatalf("%.1f control plane calls per function, the budget is %.1f", per, maxControlCallsPerFunction)
				}
			})
		}
	}
}
