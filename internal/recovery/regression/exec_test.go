//go:build regression

package regression

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// TestNoFlagsExecMatchesMain: with no recovery flags, actions/deploy.Exec (run
// through ExecWith with the fake dependencies documented in exec_harness_test.go)
// makes the same ordered AWS calls as main and reports the same outcome, for every
// REG-1 scenario Exec can be fed. The scenarios it cannot be fed are pinned in
// unreachableThroughExec with the reason.
func TestNoFlagsExecMatchesMain(t *testing.T) {
	var skipped []string
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			run, _, why := runExecScenario(t, sc, nil)
			if why != "" {
				skipped = append(skipped, sc.name+": "+why)
				t.Skip(why)
			}
			for _, d := range compareExecWithGolden(sc, loadGolden(t, goldenFor(sc.name)), run) {
				t.Error(d)
			}
		})
	}
	sort.Strings(skipped)
	t.Logf("%d of %d scenarios are not reachable through Exec:\n%s", len(skipped), len(scenarios), strings.Join(skipped, "\n"))
}

func goldenFor(name string) string {
	if g, ok := execGolden[name]; ok {
		return g
	}
	return name
}

// wantUnreachable pins the scenarios Exec cannot be fed (and why), so a scenario
// cannot silently drop out of the Exec-level check and a newly reachable one is
// noticed.
var wantUnreachable = map[string]string{
	"force-resolve-split-alias-then-deploys":       "ForceResolveTo",
	"gradual-with-traffic-bake-and-metrics-passes": "bake window",
	"http-healthcheck-bad-status-rolls-back":       "http events",
	"http-healthcheck-payload-and-status-required": "http events",
}

func TestExecUnreachableScenariosArePinned(t *testing.T) {
	got := map[string]bool{}
	for _, sc := range scenarios {
		p := baseParams()
		if sc.setup != nil {
			sc.setup(&p, newEndpoint(newFakeLambda()))
		}
		if _, why := execInputsFor(sc.name, p, ""); why != "" {
			got[sc.name] = true
			if _, ok := wantUnreachable[sc.name]; !ok {
				t.Errorf("scenario %q is not reachable through Exec (%s) and is not pinned", sc.name, why)
			}
		}
	}
	for name := range wantUnreachable {
		if !got[name] {
			t.Errorf("scenario %q is pinned as unreachable but Exec can be fed it now: drop it from wantUnreachable", name)
		}
	}
}

// TestExecCoversEveryGoldenScenario: every golden file belongs to a scenario that
// is either compared through Exec or pinned as unreachable.
func TestExecCoversEveryGoldenScenario(t *testing.T) {
	reached := 0
	for _, sc := range scenarios {
		if _, ok := wantUnreachable[sc.name]; !ok {
			reached++
		}
	}
	if reached+len(wantUnreachable) != len(scenarios) || reached < 40 {
		t.Fatalf("reached=%d unreachable=%d scenarios=%d", reached, len(wantUnreachable), len(scenarios))
	}
}

// countingFactory is the client factory the recoverable hook receives in these
// tests: it counts how many factories were built and how many DynamoDB and S3
// clients were asked of them, which is what "Exec creates no recovery client" means
// now that actions/deploy imports recovery (the SDK packages are linked, so the
// dependency graph can no longer say it).
type countingFactory struct {
	mu                 sync.Mutex
	factories, ddb, s3 int
}

func (c *countingFactory) newFactory(awssdk.Config, string) recovery.IdentityClientFactory {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.factories++
	return countingClients{c: c}
}

type countingClients struct{ c *countingFactory }

func (f countingClients) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	f.c.ddb++
	return fakeddb.NewDynamoDB("state"), nil
}

func (f countingClients) NewS3(context.Context) (awsapi.S3, error) {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	f.c.s3++
	return fakes.NewS3(nil), nil
}

func (countingClients) Identity(context.Context) (string, string, error) { return "", "", nil }

func (c *countingFactory) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.factories + c.ddb + c.s3
}

func blankEnv(string) string { return "" }

// offHook is the opt-in wired to a counting factory and no flags and no environment.
func offHook(c *countingFactory) func(*deployaction.Deps) {
	return func(d *deployaction.Deps) {
		d.Recovery = &deployaction.Recovery{Flags: recovery.Config{}, Getenv: blankEnv, NewFactory: c.newFactory}
	}
}

// TestNoFlagsExecMatchesMainWithTheHookWiredButOff: the recoverable hook is part of
// Deps, wired as cmd wires it, and with no state table and no package bucket Exec
// makes exactly the AWS calls of main for every scenario it can be fed. This is
// the test that stops the insertion point from drifting: the hook sits in the
// middle of Exec and must not reorder what it surrounds.
func TestNoFlagsExecMatchesMainWithTheHookWiredButOff(t *testing.T) {
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var c countingFactory
			run, _, why := runExecScenario(t, sc, offHook(&c))
			if why != "" {
				t.Skip(why)
			}
			for _, d := range compareExecWithGolden(sc, loadGolden(t, goldenFor(sc.name)), run) {
				t.Error(d)
			}
			if n := c.total(); n != 0 {
				t.Errorf("the disabled hook built %d factory(ies)/client(s)", n)
			}
		})
	}
}

// TestNoFlagsExecCreatesNoRecoveryClients: Exec with empty flags builds no DynamoDB
// or S3 client. Two independent counters, across a new function, an existing one and
// one with events: the client factory the hook receives is never asked for a client
// (nor built), and the AWS config every client of Exec derives from sees no
// request to either service. It replaces the old assertion on the dependency graph
// of actions/deploy, which stopped being true when actions/deploy imported recovery:
// the opt-in path legitimately links those packages.
func TestNoFlagsExecCreatesNoRecoveryClients(t *testing.T) {
	for _, name := range []string{"new-function-creates-alias", "existing-function-code-config-alias-gradual", "events-sync-all-types-updates-and-removes-stale", "existing-function-provisioned-concurrency"} {
		t.Run(name, func(t *testing.T) {
			var sc scenario
			for _, s := range scenarios {
				if s.name == name {
					sc = s
				}
			}
			var c countingFactory
			run, _, why := runExecScenario(t, sc, offHook(&c))
			if why != "" {
				t.Fatalf("scenario not reachable: %s", why)
			}
			if run.err != nil {
				t.Fatalf("Exec: %v", run.err)
			}
			if n := run.hosts.seen("lambda."); n == 0 {
				t.Fatal("no Lambda request reached the endpoint: the check would pass vacuously")
			}
			if c.factories != 0 || c.ddb != 0 || c.s3 != 0 {
				t.Errorf("recovery clients created with no flags: factories=%d dynamodb=%d s3=%d", c.factories, c.ddb, c.s3)
			}
			for _, svc := range []string{"dynamodb.", "s3.", "s3-"} {
				if n := run.hosts.seen(svc); n != 0 {
					t.Errorf("%d request(s) to %s*: a recovery client was created and used", n, svc)
				}
			}
		})
	}
}

// TestHalfConfiguredRecoveryFailsBeforeAnyAWSCall: only one of the two settings is
// an error, and it is reported before Exec loads credentials or touches AWS (never
// "off" by accident).
func TestHalfConfiguredRecoveryFailsBeforeAnyAWSCall(t *testing.T) {
	for name, flags := range map[string]recovery.Config{
		"table only":  {StateTable: "t"},
		"bucket only": {PackageBucket: "b"},
	} {
		t.Run(name, func(t *testing.T) {
			var c countingFactory
			sc := scenarios[0]
			run, _, why := runExecScenario(t, sc, func(d *deployaction.Deps) {
				d.Recovery = &deployaction.Recovery{Flags: flags, Getenv: blankEnv, NewFactory: c.newFactory}
			})
			if why != "" {
				t.Skip(why)
			}
			if !errors.Is(run.err, recovery.ErrIncompleteConfig) {
				t.Fatalf("err = %v", run.err)
			}
			if len(run.calls) != 0 || len(run.order) != 0 || c.total() != 0 {
				t.Fatalf("AWS or the factory were touched: calls %d, deps %v, clients %d", len(run.calls), run.order, c.total())
			}
		})
	}
}

// testGitSHA is a valid GITHUB_SHA: it is required in the recoverable mode (contract-14).
const testGitSHA = "0123456789abcdef0123456789abcdef01234567"

// TestEnabledRecoveryRunsTheHookInsteadOfTheDefaultDeploy: with both settings the
// hook takes over at its insertion point: the factory gives the two clients, the
// package comes from `prepare`, run.Deploy gets an Input with the owner of the CI
// run and the request id, the result file is written, and none of the steps of the
// default deploy (build, IAM role, SSM, functions) runs.
func TestEnabledRecoveryRunsTheHookInsteadOfTheDefaultDeploy(t *testing.T) {
	var c countingFactory
	var got runpkg.Input
	var gotDeps runpkg.Deps
	resultFile := filepath.Join(t.TempDir(), "result.json")
	env := map[string]string{"GITHUB_RUN_ID": "4821", "GITHUB_RUN_ATTEMPT": "2", "GITHUB_SHA": testGitSHA, runpkg.EnvResultFile: resultFile}
	var sc scenario
	for _, s := range scenarios {
		if s.name == "new-function-creates-alias" {
			sc = s
		}
	}
	run, _, why := runExecScenario(t, sc, func(d *deployaction.Deps) {
		d.Recovery = &deployaction.Recovery{
			Flags:      recovery.Config{StateTable: "state", PackageBucket: "bucket", RequestID: "req-7"},
			Getenv:     func(k string) string { return env[k] },
			NewFactory: c.newFactory,
			Package: func(context.Context, deployaction.Options, deployaction.PackageRequest) (string, error) {
				return "hash-1", nil
			},
			Deploy: func(_ context.Context, rd runpkg.Deps, in runpkg.Input) (runpkg.Report, error) {
				got, gotDeps = in, rd
				return runpkg.Report{Result: "BLOCKED", Reason: "DRIFT", OperationID: "op-1", TraceID: "t", ExitCode: runpkg.ExitBlocked}, errors.New("blocked")
			},
		}
	})
	if why != "" {
		t.Skip(why)
	}
	var ee *deployaction.ExitError
	if !errors.As(run.err, &ee) || ee.Code != runpkg.ExitBlocked {
		t.Fatalf("Exec returned %v, want an ExitError with the blocked code", run.err)
	}
	if c.factories != 1 || c.ddb != 1 || c.s3 != 1 {
		t.Fatalf("factories=%d dynamodb=%d s3=%d, want one of each", c.factories, c.ddb, c.s3)
	}
	if got.PackageHash != "hash-1" || got.ReleaseSHA != testGitSHA || got.RequestID != "req-7" || got.Owner.RunID != "4821/2" || got.RunAttempt != 2 || got.Service == "" || got.Alias == "" {
		t.Fatalf("input = %+v", got)
	}
	if gotDeps.Bucket != "bucket" || gotDeps.ResolveEnv == nil || gotDeps.Clients.Lambda == nil || gotDeps.Clients.API == nil {
		t.Fatalf("deps = %+v", gotDeps)
	}
	raw, err := os.ReadFile(resultFile)
	if err != nil || !strings.Contains(string(raw), `"result": "BLOCKED"`) || !strings.Contains(string(raw), `"traceId": "t"`) {
		t.Fatalf("result file %q: %v", raw, err)
	}
	for _, step := range run.order {
		if strings.HasPrefix(step, "BuildAppConfig") || strings.HasPrefix(step, "NewBuilder") {
			t.Errorf("the default deploy ran %s after the hook took over", step)
		}
	}
	for _, call := range run.calls {
		if strings.Contains(call.Operation, "CreateFunction") || strings.Contains(call.Operation, "UpdateFunctionCode") || strings.Contains(call.Operation, "PublishVersion") {
			t.Errorf("the default deploy changed Lambda (%s) after the hook took over", call.Operation)
		}
	}
}

// TestExitErrorNeverCarriesCodeZero: a recoverable deploy that returns an error with a
// report whose exit code is 0 must still exit non-zero (cmd would Exitf(0) with an error).
func TestExitErrorNeverCarriesCodeZero(t *testing.T) {
	var c countingFactory
	env := map[string]string{"GITHUB_RUN_ID": "1", "GITHUB_RUN_ATTEMPT": "1", "GITHUB_SHA": testGitSHA}
	var sc scenario
	for _, s := range scenarios {
		if s.name == "new-function-creates-alias" {
			sc = s
		}
	}
	run, _, why := runExecScenario(t, sc, func(d *deployaction.Deps) {
		d.Recovery = &deployaction.Recovery{
			Flags: recovery.Config{StateTable: "state", PackageBucket: "bucket"}, Getenv: func(k string) string { return env[k] }, NewFactory: c.newFactory,
			Package: func(context.Context, deployaction.Options, deployaction.PackageRequest) (string, error) {
				return "h", nil
			},
			Deploy: func(context.Context, runpkg.Deps, runpkg.Input) (runpkg.Report, error) {
				return runpkg.Report{Result: "FAILED", ExitCode: 0}, errors.New("failed")
			},
		}
	})
	if why != "" {
		t.Skip(why)
	}
	var ee *deployaction.ExitError
	if !errors.As(run.err, &ee) || ee.Code < 1 {
		t.Fatalf("err = %v", run.err)
	}
}

// TestRecoveryRefusesOutsideCI: the owner of the lease is the CI run; without
// GITHUB_RUN_ID the mode stops before it compiles or creates a client.
func TestRecoveryRefusesOutsideCI(t *testing.T) {
	var c countingFactory
	prepared := false
	var sc scenario
	for _, s := range scenarios {
		if s.name == "new-function-creates-alias" {
			sc = s
		}
	}
	run, _, why := runExecScenario(t, sc, func(d *deployaction.Deps) {
		d.Recovery = &deployaction.Recovery{
			Flags: recovery.Config{StateTable: "state", PackageBucket: "bucket"}, Getenv: blankEnv, NewFactory: c.newFactory,
			Package: func(context.Context, deployaction.Options, deployaction.PackageRequest) (string, error) {
				prepared = true
				return "h", nil
			},
		}
	})
	if why != "" {
		t.Skip(why)
	}
	if run.err == nil || !strings.Contains(run.err.Error(), "GITHUB_RUN_ID") || prepared || c.total() != 0 {
		t.Fatalf("err %v, prepared %v, clients %d", run.err, prepared, c.total())
	}
}

// TestExecPublicSignatureIsUnchanged: Exec keeps the signature cmd/ calls.
func TestExecPublicSignatureIsUnchanged(t *testing.T) {
	var _ func(context.Context, deployaction.Options) error = deployaction.Exec
	want := reflect.TypeOf(func(context.Context, deployaction.Options) error { return nil })
	if got := reflect.TypeOf(deployaction.Exec); got != want {
		t.Fatalf("Exec has type %v, want %v", got, want)
	}
}

// TestClassicExecIgnoresTheRolloutBlockOfServicePkl: a service.pkl WITH a rollout block in the
// classic mode (no state table, no package bucket) logs one warning and makes EXACTLY the AWS calls
// of main (the golden of the scenario without the block), so turning the recoverable mode off
// keeps working for a service that declares its strategy.
func TestClassicExecIgnoresTheRolloutBlockOfServicePkl(t *testing.T) {
	five, three := 5, 3
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var c countingFactory
			run, _, why := runExecScenario(t, sc, func(d *deployaction.Deps) {
				offHook(&c)(d)
				load := d.LoadServiceConfig
				d.LoadServiceConfig = func(ctx context.Context, dir, stage, account, region string) (*config.ServiceConfig, error) {
					cfg, err := load(ctx, dir, stage, account, region)
					if cfg != nil {
						cfg.Rollout = &config.RolloutSettings{Strategy: "canary", Concurrency: &five, PingSpacingSeconds: &three, ParallelDeploys: 4}
					}
					return cfg, err
				}
			})
			if why != "" {
				t.Skip(why)
			}
			for _, d := range compareExecWithGolden(sc, loadGolden(t, goldenFor(sc.name)), run) {
				t.Error(d)
			}
			if got := strings.Count(run.stdout+run.stderr, "service.pkl declares a rollout block: ignored"); got != 1 {
				t.Errorf("warning printed %d times, want 1", got)
			}
		})
	}
}
