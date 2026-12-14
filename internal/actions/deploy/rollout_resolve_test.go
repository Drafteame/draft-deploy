package deploy

import (
	"context"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

func TestResolveRolloutTypoIsAnError(t *testing.T) {
	_, err := resolveRollout(Options{Rollout: "canry"}, &config.ServiceConfig{Stage: "dev"})
	if err == nil || !strings.Contains(err.Error(), `unknown rollout strategy "canry"`) {
		t.Fatalf("err = %v", err)
	}
}

// canary was retired: the flag and the service.pkl are refused with the replacement, before anything is deployed.
func TestResolveRolloutRefusesTheRetiredCanary(t *testing.T) {
	for name, tc := range map[string]struct {
		opts Options
		svc  *config.ServiceConfig
	}{
		"flag": {Options{Rollout: "canary"}, &config.ServiceConfig{Stage: "dev"}},
		"pkl":  {Options{}, &config.ServiceConfig{Stage: "prod", Rollout: &config.RolloutSettings{Strategy: "canary"}}},
	} {
		_, err := resolveRollout(tc.opts, tc.svc)
		if err == nil || !strings.Contains(err.Error(), "use gradual") || !strings.Contains(err.Error(), "run rollback") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestResolveRolloutPrecedenceAndDefaults(t *testing.T) {
	three := 3
	svc := &config.ServiceConfig{Stage: "dev", Rollout: &config.RolloutSettings{Strategy: "gradual", Concurrency: &three}}
	r, err := resolveRollout(Options{}, svc)
	if err != nil || r.Strategy != config.StrategyGradual || r.Concurrency != 3 {
		t.Fatalf("pkl: %+v %v", r, err)
	}
	r, err = resolveRollout(Options{Rollout: "direct", Concurrency: 8, ConcurrencySet: true}, svc)
	if err != nil || r.Strategy != config.StrategyDirect || r.Concurrency != 8 {
		t.Fatalf("flag: %+v %v", r, err)
	}
	if r, err = resolveRollout(Options{}, &config.ServiceConfig{Stage: "prod"}); err != nil || r.Strategy != config.StrategyGradual || len(r.Steps) != 4 {
		t.Fatalf("prod default: %+v %v", r, err)
	}
	if _, err = resolveRollout(Options{Rollout: "direct"}, &config.ServiceConfig{Stage: "prod"}); err == nil {
		t.Fatal("--rollout direct accepted in prod")
	}
	if _, err = resolveRollout(Options{Concurrency: 0, ConcurrencySet: true}, svc); err == nil {
		t.Fatal("--concurrency 0 accepted")
	}
	if _, err = resolveRollout(Options{RolloutSteps: "10,x"}, svc); err == nil {
		t.Fatal("bad steps accepted")
	}
}

func TestRecoveryRunStrategy(t *testing.T) {
	if got := (recoveryRun{opts: Options{Rollout: "gradual"}}).strategy(); got != deployer.RolloutStrategyGradual {
		t.Fatalf("fallback: %s", got)
	}
	r, _ := strategy.Resolve("dev", nil, strategy.Flags{})
	if got := (recoveryRun{rollout: r}).strategy(); got != deployer.RolloutStrategyDirect {
		t.Fatalf("resolved: %s", got)
	}
}

// Pattern F15: the strategy flags and the pkl block are refused outside the recoverable mode.
func TestStrategyFlagsWithoutRecoveryFailBeforeAnyCall(t *testing.T) {
	deps := Deps{LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) {
		t.Fatal("a dependency was called before the refusal")
		return awssdk.Config{}, nil
	}}
	for _, o := range []Options{{ConcurrencySet: true, Concurrency: 2}, {WatchSecondsSet: true}, {TrafficLookbackSecondsSet: true, TrafficLookbackSeconds: 300}} {
		err := ExecWith(t.Context(), o, deps)
		if err == nil || !strings.Contains(err.Error(), "need --state-table and --package-bucket") {
			t.Fatalf("%+v: err = %v", o, err)
		}
	}
}

// --safe-deploy reaches the resolver: dev and feature get the 60 s watch, prod is not changed.
func TestResolveRolloutSafeDeploy(t *testing.T) {
	for _, stage := range []string{"dev", "feature"} {
		plain, err := resolveRollout(Options{}, &config.ServiceConfig{Stage: stage})
		if err != nil || plain.Watch != 0 {
			t.Fatalf("%s: %+v %v, want no watch by default", stage, plain, err)
		}
		safe, err := resolveRollout(Options{SafeDeploy: true}, &config.ServiceConfig{Stage: stage})
		if err != nil || safe.Watch != strategy.SafeDeployWatch || !safe.Safe {
			t.Fatalf("%s: %+v %v, want the 60 s watch", stage, safe, err)
		}
	}
	prod, err := resolveRollout(Options{SafeDeploy: true}, &config.ServiceConfig{Stage: "prod"})
	if err != nil || prod.Safe || prod.Strategy != config.StrategyGradual {
		t.Fatalf("prod: %+v %v", prod, err)
	}
}
