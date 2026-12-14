package strategy

import (
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Dev and feature release directly with no watch and three pings 1 s apart; prod does not change.
func TestFastDevDefaults(t *testing.T) {
	for _, stage := range []string{"dev", "feature"} {
		r, err := Resolve(stage, nil, Flags{})
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		if r.Strategy != config.StrategyDirect || r.Watch != 0 || r.PingSpacing != sec(1) || r.Safe {
			t.Errorf("%s: strategy %s watch %s spacing %s safe %v, want direct, no watch, 1 s pings", stage, r.Strategy, r.Watch, r.PingSpacing, r.Safe)
		}
		p, err := Build(r, map[string]model.TrafficClass{"a": model.TrafficWithTraffic, "b": ""})
		if err != nil {
			t.Fatal(err)
		}
		if p.Watch != 0 || p.MetricsWindow || p.FinalPings != 3 || p.PingSpacing != sec(1) {
			t.Errorf("%s plan: watch %s window %v pings %d spacing %s", stage, p.Watch, p.MetricsWindow, p.FinalPings, p.PingSpacing)
		}
	}
	prod, err := Resolve("prod", nil, Flags{})
	if err != nil {
		t.Fatal(err)
	}
	if prod.Strategy != config.StrategyGradual || prod.Watch != 0 || prod.PingSpacing != sec(3) || len(prod.Steps) != 4 || prod.Step != sec(45) {
		t.Errorf("prod changed: %+v", prod)
	}
}

// service.pkl still sets the three waits in dev and feature.
func TestFastDevServiceOverride(t *testing.T) {
	svc := &config.RolloutSettings{WatchSeconds: ip(30), PingIntervalSeconds: ip(10), PingSpacingSeconds: ip(5)}
	for _, stage := range []string{"dev", "feature"} {
		r, err := Resolve(stage, svc, Flags{})
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		if r.Watch != sec(30) || r.PingInterval != sec(10) || r.PingSpacing != sec(5) {
			t.Errorf("%s: watch %s interval %s spacing %s", stage, r.Watch, r.PingInterval, r.PingSpacing)
		}
	}
}

func TestSafeDeploy(t *testing.T) {
	for _, stage := range []string{"dev", "feature"} {
		r, err := Resolve(stage, nil, Flags{SafeDeploy: true})
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		if r.Watch != 60*time.Second || !r.Safe || r.PingInterval != sec(20) {
			t.Errorf("%s: watch %s safe %v interval %s, want a 60 s watch pinged every 20 s", stage, r.Watch, r.Safe, r.PingInterval)
		}
		// Even when every function was measured and has no traffic, the watch runs and every function is judged by metrics.
		p, err := Build(r, map[string]model.TrafficClass{"a": model.TrafficLow, "b": model.TrafficLow})
		if err != nil {
			t.Fatal(err)
		}
		if p.Watch != 60*time.Second || !p.MetricsWindow || p.Judge["a"] != JudgeMetrics || p.Judge["b"] != JudgeMetrics {
			t.Errorf("%s plan: %+v", stage, p)
		}
	}
	// Without safe deploy the same functions are judged by the healthcheck and there is no watch.
	r, _ := Resolve("dev", nil, Flags{})
	if p, _ := Build(r, map[string]model.TrafficClass{"a": model.TrafficLow}); p.Watch != 0 || p.Judge["a"] != JudgeHealthcheck {
		t.Errorf("plain dev plan: %+v", p)
	}
	// A watch given explicitly wins over the 60 s of safe deploy, and the service's own watch is kept.
	if r, err := Resolve("dev", nil, Flags{SafeDeploy: true, WatchSeconds: ip(20)}); err != nil || r.Watch != sec(20) || !r.Safe {
		t.Errorf("flag watch: %+v %v", r, err)
	}
	if r, err := Resolve("dev", &config.RolloutSettings{WatchSeconds: ip(40)}, Flags{SafeDeploy: true}); err != nil || r.Watch != sec(40) || !r.Safe {
		t.Errorf("pkl watch: %+v %v", r, err)
	}
	// --rollout-watch-seconds 0 with safe deploy is no watch at all: nothing to be safe about.
	if r, err := Resolve("dev", nil, Flags{SafeDeploy: true, WatchSeconds: ip(0)}); err != nil || r.Watch != 0 || r.Safe {
		t.Errorf("flag watch 0: %+v %v", r, err)
	}
	// Prod is progressive whatever safe deploy says.
	prod, err := Resolve("prod", nil, Flags{SafeDeploy: true})
	plain, _ := Resolve("prod", nil, Flags{})
	if err != nil || prod.Safe || prod.Watch != 0 || prod.Strategy != config.StrategyGradual || prod.Step != plain.Step || len(prod.Steps) != len(plain.Steps) {
		t.Errorf("prod with safe deploy: %+v %v", prod, err)
	}
}

// A strict stage never degrades to direct (DEV-1143) and --safe-deploy does not touch it: prod with no traffic at all keeps the
// full stages, judged by the healthcheck, with no watch and no bake; dev with the same traffic is direct and, plain, has no watch.
func TestStrictStageIgnoresSafeDeployAndNeverDegrades(t *testing.T) {
	noTraffic := map[string]model.TrafficClass{"a": model.TrafficLow, "b": model.TrafficLow}
	for _, f := range []Flags{{}, {SafeDeploy: true}} {
		r, err := Resolve("prod", nil, f)
		if err != nil {
			t.Fatal(err)
		}
		p, err := Build(r, noTraffic)
		if err != nil {
			t.Fatal(err)
		}
		if p.Strategy != config.StrategyGradual || p.Degraded || len(p.Stages) != 4 || p.Watch != 0 || p.Bake != 0 || !p.MetricsWindow {
			t.Errorf("prod (safe=%v) plan: strategy %s degraded %v stages %d watch %s bake %s window %v",
				f.SafeDeploy, p.Strategy, p.Degraded, len(p.Stages), p.Watch, p.Bake, p.MetricsWindow)
		}
		if p.Judge["a"] != JudgeHealthcheck || p.Judge["b"] != JudgeHealthcheck {
			t.Errorf("prod (safe=%v) must judge no-traffic functions by the healthcheck: %+v", f.SafeDeploy, p.Judge)
		}
	}

	r, err := Resolve("dev", nil, Flags{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := Build(r, noTraffic)
	if err != nil {
		t.Fatal(err)
	}
	if p.Strategy != config.StrategyDirect || len(p.Stages) != 0 || p.Watch != 0 || p.MetricsWindow {
		t.Errorf("dev plan: strategy %s stages %d watch %s window %v", p.Strategy, len(p.Stages), p.Watch, p.MetricsWindow)
	}
}
