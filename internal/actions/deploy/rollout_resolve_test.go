package deploy

import (
	"context"
	"os"
	"path/filepath"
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

func TestResolveRolloutPrecedenceAndDefaults(t *testing.T) {
	three := 3
	svc := &config.ServiceConfig{Stage: "dev", Rollout: &config.RolloutSettings{Strategy: "canary", Concurrency: &three}}
	r, err := resolveRollout(Options{}, svc)
	if err != nil || r.Strategy != config.StrategyCanary || r.Concurrency != 3 {
		t.Fatalf("pkl: %+v %v", r, err)
	}
	r, err = resolveRollout(Options{Rollout: "direct", Concurrency: 8, ConcurrencySet: true}, svc)
	if err != nil || r.Strategy != config.StrategyDirect || r.Concurrency != 8 {
		t.Fatalf("flag: %+v %v", r, err)
	}
	if r, err = resolveRollout(Options{}, &config.ServiceConfig{Stage: "prod"}); err != nil || r.Strategy != config.StrategyCanary {
		t.Fatalf("prod default: %+v %v", r, err)
	}
	if _, err = resolveRollout(Options{Concurrency: 0, ConcurrencySet: true}, svc); err == nil {
		t.Fatal("--concurrency 0 accepted")
	}
	if _, err = resolveRollout(Options{RolloutSteps: "10,x"}, svc); err == nil {
		t.Fatal("bad steps accepted")
	}
}

func TestRecoveryRunStrategy(t *testing.T) {
	if got := (recoveryRun{opts: Options{Rollout: "canary"}}).strategy(); got != deployer.RolloutStrategyCanary {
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
	for _, o := range []Options{{ConcurrencySet: true, Concurrency: 2}, {WatchSecondsSet: true}} {
		err := ExecWith(t.Context(), o, deps)
		if err == nil || !strings.Contains(err.Error(), "need --state-table and --package-bucket") {
			t.Fatalf("%+v: err = %v", o, err)
		}
	}
}

func TestStrategyInPklWithoutRecoveryIsRefused(t *testing.T) {
	deps := DefaultDeps()
	deps.LoadAWSConfig = func(context.Context, string) (awssdk.Config, error) { return awssdk.Config{Region: "us-east-2"}, nil }
	deps.GetAccountID = func(context.Context, awssdk.Config) (string, error) { return "111111111111", nil }
	deps.LoadServiceConfig = func(context.Context, string, string, string, string) (*config.ServiceConfig, error) {
		return &config.ServiceConfig{Name: "s", Stage: "dev", Rollout: &config.RolloutSettings{Strategy: "direct"}}, nil
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "service.pkl"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := ExecWith(t.Context(), Options{ServiceDir: dir, Stage: "dev"}, deps)
	if err == nil || !strings.Contains(err.Error(), "rollout.strategy needs --state-table") {
		t.Fatalf("err = %v", err)
	}
}
