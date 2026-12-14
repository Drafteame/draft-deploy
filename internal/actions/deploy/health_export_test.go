package deploy

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
)

func healthService(t *testing.T) (string, *config.ServiceConfig) {
	t.Helper()
	dir := t.TempDir()
	for key, src := range map[string]string{
		"api":    "package main\nfunc main() {}\n",
		"worker": "package main\nimport _ \"example.com/x/projects/framev2/engine\"\nfunc main() {}\n",
		"cron":   "package main\nfunc main() {}\n",
	} {
		d := filepath.Join(dir, "cmd", key)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "main.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.ServiceConfig{
		Name: "svc", Stage: "dev", Alias: "live", Architecture: "arm64",
		Functions: map[string]config.FunctionConfig{
			"api":    {Events: []map[string]any{{"httpApi": map[string]any{"path": "/"}}}},
			"worker": {Events: []map[string]any{{"sqs": map[string]any{}}}},
			"cron":   {Events: []map[string]any{{"schedule": "rate(1 minute)"}}}, // no health supported
			"ghost":  {},                                                         // no source
		},
	}
	return dir, cfg
}

// The rollback judges a function with EXACTLY the check the deploy computes.
func TestServiceHealthIsTheDeploysCalculation(t *testing.T) {
	dir, cfg := healthService(t)
	got, problems := ServiceHealth(dir, cfg)
	for _, key := range []string{"api", "worker", "cron"} {
		resolved, err := cfg.ResolveFunction(key)
		if err != nil {
			t.Fatal(err)
		}
		want, err := functionHealth(dir, key, resolved, deployer.RolloutStrategyGradual)
		if err != nil {
			if key != "cron" { // the deploy refuses a gradual rollout with no healthcheck; a rollback does not
				t.Fatal(err)
			}
			want, _ = functionHealth(dir, key, resolved, deployer.RolloutStrategyDirect)
		}
		if !reflect.DeepEqual(got[resolved.AWSName], want) {
			t.Fatalf("%s: ServiceHealth = %+v, the deploy computes %+v", key, got[resolved.AWSName], want)
		}
	}
	api, _ := cfg.ResolveFunction("api")
	if h := got[api.AWSName]; !h.Enabled || !h.RequireHTTPStatus {
		t.Fatalf("api = %+v, want an HTTP healthcheck", h)
	}
	cron, _ := cfg.ResolveFunction("cron")
	if got[cron.AWSName].Enabled {
		t.Fatal("cron has no supported healthcheck: it must not be invented")
	}
	if _, has := got["svc-dev-ghost"]; has || len(problems) != 1 {
		t.Fatalf("ghost: map = %v, problems = %v: a function with no source is named and left out", got, problems)
	}
}
