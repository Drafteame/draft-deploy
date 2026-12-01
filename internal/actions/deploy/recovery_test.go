package deploy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Both Lambda clients make ONE attempt in the SDK (the engine owns the retries of what mutates; the
// reads retry through the limiter, ratelimit.WrapReads, so that every retry is paced and learned
// from), every call but the healthchecks goes through the one limiter of the process, and the
// healthchecks (data plane) keep the raw single-attempt client.
func TestProductionClientsPutTheLimiterInFrontOfEveryLambdaCall(t *testing.T) {
	lim, err := ratelimit.New(ratelimit.ForParallelDeploys(1))
	if err != nil {
		t.Fatal(err)
	}
	c := productionClients(awssdk.Config{Region: "us-east-1"}, "123456789012", lim)
	if _, ok := c.Lambda.(*ratelimit.Client); !ok {
		t.Fatalf("Lambda is %T, want the limited client", c.Lambda)
	}
	if _, ok := c.Triggers.(*ratelimit.Client); !ok {
		t.Fatalf("Triggers is %T, want the limited client", c.Triggers)
	}
	if _, ok := c.Permissions.(*ratelimit.Client); !ok {
		t.Fatalf("Permissions is %T, want the limited client", c.Permissions)
	}
	rd, ok := c.Reader.(*ratelimit.ReadClient)
	if !ok {
		t.Fatalf("Reader is %T, want the limited, retrying read client", c.Reader)
	}
	if c.Aliases != awsapi.LambdaAliasLister(rd) || c.Lifecycle != lifecycle.TriggerLister(rd) {
		t.Fatal("the alias lister and the trigger lister must read through the same limited client")
	}
	inv, ok := c.Invoker.(*lambda.Client)
	if !ok {
		t.Fatalf("Invoker is %T: the healthchecks are data plane and are not limited", c.Invoker)
	}
	if o := inv.Options(); o.RetryMaxAttempts != 1 || o.Retryer == nil || o.Retryer.MaxAttempts() != 1 {
		t.Fatalf("the Lambda client retries inside the SDK: %+v", o.RetryMaxAttempts)
	}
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

// Pattern F15: --parallel-deploys and rollout.parallelDeploys in the classic mode are refused before
// any dependency is touched (the flag) or before anything is deployed (the setting of service.pkl).
func TestParallelDeploysIsRecoverableOnly(t *testing.T) {
	deps := Deps{LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) {
		t.Fatal("a dependency was called before the refusal")
		return awssdk.Config{}, nil
	}}
	err := ExecWith(t.Context(), Options{ParallelDeploys: 4}, deps)
	if err == nil || !strings.Contains(err.Error(), "--parallel-deploys needs --state-table and --package-bucket") {
		t.Fatalf("err = %v", err)
	}

	deps = Deps{
		LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) { return awssdk.Config{Region: "us-east-1"}, nil },
		GetAccountID:  func(context.Context, awssdk.Config) (string, error) { return "123456789012", nil },
		LoadServiceConfig: func(context.Context, string, string, string, string) (*config.ServiceConfig, error) {
			return &config.ServiceConfig{Name: "svc", Stage: "dev", Rollout: &config.RolloutSettings{ParallelDeploys: 4}}, nil
		},
	}
	dir := t.TempDir()
	if werr := os.WriteFile(filepath.Join(dir, "service.pkl"), nil, 0o600); werr != nil {
		t.Fatal(werr)
	}
	err = ExecWith(t.Context(), Options{ServiceDir: dir}, deps)
	if err == nil || !strings.Contains(err.Error(), "rollout.parallelDeploys needs --state-table and --package-bucket") {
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
