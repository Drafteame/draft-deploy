package deploy

import (
	"context"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// EVERY Lambda field of the clients is the one limited client (lambdaclient.Lambda): every call, read or
// write, goes through the process limiter, the reads are retried by it (12 attempts, Retry-After), the SDK
// makes ONE attempt (the engine owns the retries of what mutates) and the healthcheck Invoke, data plane,
// is the same client (not paced, its loop is the healthcheck's own).
func TestProductionClientsPutTheLimiterInFrontOfEveryLambdaCall(t *testing.T) {
	lim, err := ratelimit.New(ratelimit.ForParallelDeploys(1))
	if err != nil {
		t.Fatal(err)
	}
	c := productionClients(awssdk.Config{Region: "us-east-1"}, "123456789012", lim)
	lam, ok := c.Lambda.(*ratelimit.Client)
	if !ok {
		t.Fatalf("Lambda is %T, want the limited client", c.Lambda)
	}
	for name, got := range map[string]any{
		"Reader": c.Reader, "Invoker": c.Invoker, "Aliases": c.Aliases, "Lifecycle": c.Lifecycle, "Triggers": c.Triggers, "Permissions": c.Permissions,
	} {
		if got != any(lam) {
			t.Fatalf("%s is %T, want the one limited client", name, got)
		}
	}
	var _ awsapi.LambdaAliasLister = lam
	var _ lifecycle.TriggerLister = lam
}

func recoveryRunWith(opts Options, svc *config.ServiceConfig) recoveryRun {
	return recoveryRun{opts: opts, svcCfg: svc}
}

// --parallel-deploys, then DRAFT_DEPLOY_PARALLEL_DEPLOYS, then rollout.parallelDeploys, then 1; anything
// that is not a positive integer is refused.
func TestParallelDeploysPrecedence(t *testing.T) {
	pkl := &config.ServiceConfig{Rollout: &config.RolloutSettings{ParallelDeploys: 7}}
	for name, tc := range map[string]struct {
		opts Options
		env  string
		svc  *config.ServiceConfig
		want int
		bad  bool
	}{
		"nothing: a single service":     {want: 1},
		"pkl":                           {svc: pkl, want: 7},
		"env over pkl":                  {svc: pkl, env: "12", want: 12},
		"flag over env and pkl":         {svc: pkl, env: "12", opts: Options{ParallelDeploys: 30}, want: 30},
		"a bad env is refused":          {env: "many", bad: true},
		"zero env is refused":           {env: "0", bad: true},
		"a negative flag is refused":    {opts: Options{ParallelDeploys: -1}, bad: true},
		"a service without the setting": {svc: &config.ServiceConfig{}, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := &Recovery{Getenv: func(k string) string {
				if k == ratelimit.ParallelDeploysEnv {
					return tc.env
				}
				return ""
			}}
			got, err := r.parallelDeploys(recoveryRunWith(tc.opts, tc.svc))
			if (err != nil) != tc.bad || (!tc.bad && got != tc.want) {
				t.Fatalf("got %d err %v, want %d bad=%v", got, err, tc.want, tc.bad)
			}
		})
	}
}

// Pattern F15: --parallel-deploys in the classic mode is refused before any dependency is touched.
// The rollout block of service.pkl is NOT refused there: the classic deploy ignores it with a warning
// (TestClassicExecIgnoresTheRolloutBlockOfServicePkl).
func TestParallelDeploysIsRecoverableOnly(t *testing.T) {
	deps := Deps{LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) {
		t.Fatal("a dependency was called before the refusal")
		return awssdk.Config{}, nil
	}}
	err := ExecWith(t.Context(), Options{ParallelDeploys: 4}, deps)
	if err == nil || !strings.Contains(err.Error(), "--parallel-deploys needs --state-table and --package-bucket") {
		t.Fatalf("err = %v", err)
	}
}

// --safe-deploy (or DRAFT_DEPLOY_SAFE_DEPLOY) only makes sense in the recoverable mode: refused before any dependency is touched.
func TestSafeDeployIsRecoverableOnly(t *testing.T) {
	deps := Deps{LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) {
		t.Fatal("a dependency was called before the refusal")
		return awssdk.Config{}, nil
	}}
	err := ExecWith(t.Context(), Options{SafeDeploy: true}, deps)
	if err == nil || !strings.Contains(err.Error(), "--safe-deploy needs --state-table and --package-bucket") {
		t.Fatalf("err = %v", err)
	}
}

// --function is accepted in recoverable mode: the package step and the deploy run, and the
// package step sees the selected key (it builds only that function and marks the manifest).
func TestRecoveryAcceptsFunctionAndHandsItToThePackage(t *testing.T) {
	c := &adoptCalls{}
	h := adoptHook(c, adoptEnv(nil), nil)
	var got string
	pkg := h.Package
	h.Package = func(ctx context.Context, o Options, r PackageRequest) (string, error) {
		got = o.Function
		return pkg(ctx, o, r)
	}
	if err := execAdopt(h, Options{Function: "one"}); err != nil {
		t.Fatal(err)
	}
	if got != "one" || strings.Join(c.order, ",") != "package,deploy" {
		t.Fatalf("function %q order %v", got, c.order)
	}
}

// The same refusal and text as the default deploy: a service with HTTP API routes cannot be
// deployed with --function, whatever the mode.
func TestFunctionIsRefusedWithHTTPAPIRoutes(t *testing.T) {
	err := checkFunctionScope("one", httpapi.Desired{Routes: []httpapi.Route{{}}})
	if err == nil || err.Error() != "--function cannot be combined with HTTP API routes; deploy the service to reconcile the complete API" {
		t.Fatalf("err %v", err)
	}
	if checkFunctionScope("", httpapi.Desired{Routes: []httpapi.Route{{}}}) != nil || checkFunctionScope("one", httpapi.Desired{}) != nil {
		t.Fatal("refused with no --function or with no routes")
	}
}

func inputFor(t *testing.T, env map[string]string, opts Options) (run.Input, error) {
	t.Helper()
	r := &Recovery{Getenv: func(k string) string { return env[k] }}
	rr := recoveryRun{opts: opts, svcCfg: &config.ServiceConfig{Name: "svc", Stage: "dev"}, policy: &deployer.RolloutConfig{}}
	return r.input(t.Context(), rr, store.Owner{Name: "1/1/x", RunID: "1/1"}, 1, "req")
}

// Input.StackName comes from DRAFT_DEPLOY_STACK_NAME (S6): the explicit stack of the service.
func TestInputCarriesTheStackName(t *testing.T) {
	in, err := inputFor(t, map[string]string{EnvStackName: "legacy-stack"}, Options{})
	if err != nil || in.StackName != "legacy-stack" {
		t.Fatalf("stack %q err %v", in.StackName, err)
	}
	if in, _ = inputFor(t, nil, Options{}); in.StackName != "" {
		t.Fatalf("stack %q, want the empty fallback", in.StackName)
	}
}

// --reauthorize reaches Input.Reauthorize with who (the CI actor) and why; without the
// flag there is none (so a stale package stops with StalePackageError in run.Run), and
// the reason alone, or the flag without actor or reason, is refused.
func TestInputCarriesTheReauthorization(t *testing.T) {
	env := map[string]string{"GITHUB_ACTOR": "octocat"}
	in, err := inputFor(t, env, Options{Reauthorize: true, ReauthorizeReason: "hotfix"})
	if err != nil || in.Reauthorize == nil || in.Reauthorize.Actor != "octocat" || in.Reauthorize.Reason != "hotfix" {
		t.Fatalf("input %+v err %v", in.Reauthorize, err)
	}
	if in, err = inputFor(t, env, Options{}); err != nil || in.Reauthorize != nil {
		t.Fatalf("no flag: %+v %v", in.Reauthorize, err)
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		opts Options
	}{
		"no reason":    {env, Options{Reauthorize: true}},
		"no actor":     {nil, Options{Reauthorize: true, ReauthorizeReason: "x"}},
		"reason alone": {env, Options{ReauthorizeReason: "x"}},
	} {
		if _, err := inputFor(t, tc.env, tc.opts); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// --reauthorize (or its reason) in the classic mode is refused before ANY dependency
// is touched; nothing changes when neither flag is set.
func TestReauthorizeWithoutRecoveryFailsBeforeAnyCall(t *testing.T) {
	boom := func() { t.Fatal("a dependency was called before the refusal") }
	deps := Deps{
		LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) { boom(); return awssdk.Config{}, nil },
	}
	for name, opts := range map[string]Options{
		"reauthorize":        {Reauthorize: true},
		"reason only":        {ReauthorizeReason: "x"},
		"both, half-set env": {Reauthorize: true, ReauthorizeReason: "x"},
	} {
		err := ExecWith(t.Context(), opts, deps)
		if err == nil || !strings.Contains(err.Error(), "--reauthorize needs --state-table and --package-bucket") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
