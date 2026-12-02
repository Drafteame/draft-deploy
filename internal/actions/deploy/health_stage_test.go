package deploy

import (
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// The healthcheck rule of the recoverable deploy, as the code does it: dev and feature need none with
// direct; canary and gradual need one at any stage (validateHealthPolicy, today's rule); prod (and any
// strict stage) needs one for EVERY strategy. allowUnsafeDeploy is the exception at all of them. It is an
// input error: it comes out of input(), before prepare and before any client or AWS call.
func TestHealthcheckRequirementPerStageAndStrategy(t *testing.T) {
	dir, base := healthService(t) // "cron" has a schedule event: no healthcheck is possible
	for _, tc := range []struct {
		stage, strat string
		unsafe       bool
		refused      bool
	}{
		{"dev", "direct", false, false},
		{"feature", "direct", false, false},
		{"dev", "canary", false, true},
		{"dev", "gradual", false, true},
		{"dev", "canary", true, false},
		{"prod", "direct", false, true},
		{"prod", "canary", false, true},
		{"prod", "gradual", false, true},
		{"prod", "direct", true, false},
		{"staging", "direct", false, true},
	} {
		cfg := *base
		cfg.Stage = tc.stage
		cfg.Functions = map[string]config.FunctionConfig{"cron": {Events: base.Functions["cron"].Events, AllowUnsafeDeploy: tc.unsafe}}
		ro, err := strategy.Resolve(tc.stage, &config.RolloutSettings{Strategy: tc.strat}, strategy.Flags{})
		if err != nil && tc.strat == "direct" && strategy.IsStrict(tc.stage) {
			// direct is refused on a strict stage from the pkl as well as from the flag, before any healthcheck rule is reached
			if !strings.Contains(err.Error(), "not allowed on stage") {
				t.Errorf("%+v: err = %v", tc, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		pol := ro.Policy()
		r := &Recovery{Getenv: func(string) string { return "" }}
		rr := recoveryRun{svcCfg: &cfg, serviceDir: dir, funcs: []string{"cron"}, policy: &pol, rollout: ro}
		_, err = r.input(t.Context(), rr, store.Owner{Name: "1/1/x", RunID: "1/1"}, 1, "req")
		if (err != nil) != tc.refused {
			t.Errorf("%+v: err = %v, refused want %v", tc, err, tc.refused)
		}
		if err != nil && !strings.Contains(err.Error(), "healthcheck") {
			t.Errorf("%+v: err = %v", tc, err)
		}
	}
}

// A function the stage disables needs no healthcheck there: prod still refuses it where it is enabled
// and the strict rules for the functions that stay are unchanged.
func TestStrictStageDoesNotAskAHealthcheckOfADisabledFunction(t *testing.T) {
	dir, base := healthService(t)
	cron := base.Functions["cron"]
	for stage, wantRefused := range map[string]bool{"prod": false, "dev": true} {
		cfg := *base
		cfg.Stage = stage
		cfg.Functions = map[string]config.FunctionConfig{"cron": cron}
		cfg.Skipped = nil
		if !wantRefused {
			cfg.Functions = map[string]config.FunctionConfig{}
			cfg.Skipped = []string{"cron"}
		}
		ro, err := strategy.Resolve(stage, &config.RolloutSettings{Strategy: "canary"}, strategy.Flags{})
		if err != nil {
			t.Fatal(err)
		}
		pol := ro.Policy()
		r := &Recovery{Getenv: func(string) string { return "" }}
		var funcs []string
		for k := range cfg.Functions {
			funcs = append(funcs, k)
		}
		rr := recoveryRun{svcCfg: &cfg, serviceDir: dir, funcs: funcs, policy: &pol, rollout: ro}
		_, err = r.input(t.Context(), rr, store.Owner{Name: "1/1/x", RunID: "1/1"}, 1, "req")
		if (err != nil) != wantRefused {
			t.Errorf("%s: err = %v, refused want %v", stage, err, wantRefused)
		}
	}
}
