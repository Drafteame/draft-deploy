package config

import (
	"strings"
	"testing"
)

func TestParseStrategy(t *testing.T) {
	for _, ok := range []string{"direct", "gradual"} {
		if _, err := ParseStrategy(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Direct", "canry", "gradual "} {
		if _, err := ParseStrategy(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// canary was retired: it is refused with the replacement and the way out of a deploy that began with it.
func TestParseStrategyRefusesTheRetiredCanary(t *testing.T) {
	_, err := ParseStrategy("canary")
	if err == nil || !strings.Contains(err.Error(), "use gradual") || !strings.Contains(err.Error(), "run rollback") {
		t.Fatalf("canary: %v", err)
	}
	if err := (&RolloutSettings{Strategy: "canary"}).Validate(); err == nil || !strings.Contains(err.Error(), "rollout.strategy") || !strings.Contains(err.Error(), "use gradual") {
		t.Fatalf("pkl canary: %v", err)
	}
}

func TestParseRolloutBlock(t *testing.T) {
	good := `{"stage":"dev","name":"svc","rollout":{"strategy":"direct","concurrency":4,"stepSeconds":30,"errorThreshold":0.05,"steps":[10,50]}}`
	cfg, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Rollout
	if r.Strategy != "direct" || *r.Concurrency != 4 || *r.StepSeconds != 30 || *r.ErrorThreshold != 0.05 || len(r.Steps) != 2 || r.DeclaredField() == "" {
		t.Fatalf("%+v", r)
	}
	if cfg, _ = Parse([]byte(`{"stage":"dev","name":"svc"}`)); cfg.Rollout.DeclaredField() != "" {
		t.Fatal("nil rollout declares a field")
	}
	bad := map[string]string{
		`"strategy":"canry"`: "rollout.strategy", `"concurrency":0`: "concurrency", `"concurrency":26`: "concurrency",
		`"steps":[50,10]`: "steps", `"steps":[0]`: "steps", `"bakeSeconds":-1`: "negative",
		`"errorThreshold":1.5`: "errorThreshold", `"minInvocations":-1`: "minInvocations", `"parallelDeploys":-1`: "parallelDeploys",
	}
	for block, want := range bad {
		_, err := Parse([]byte(`{"stage":"dev","name":"svc","rollout":{` + block + `}}`))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", block, err)
		}
	}
}
