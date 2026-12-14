package strategy

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func ip(v int) *int           { return &v }
func fp(v float64) *float64   { return &v }
func sec(n int) time.Duration { return time.Duration(n) * time.Second }

func TestResolveDefaults(t *testing.T) {
	cases := []struct {
		stage    string
		want     config.Strategy
		steps    []int
		step     time.Duration
		bake     time.Duration
		strict   bool
		delay    time.Duration
		eval     time.Duration
		conc     int
		pingSpac time.Duration
		watch    time.Duration
	}{
		// dev and feature: direct to 100% then a 60 s watch. prod and every other stage: the progressive plan.
		{"dev", config.StrategyDirect, nil, 0, 0, false, sec(30), sec(30), 10, sec(1), sec(60)},
		{"feature", config.StrategyDirect, nil, 0, 0, false, sec(30), sec(30), 10, sec(1), sec(60)},
		{"prod", config.StrategyGradual, []int{5, 20, 50, 75}, sec(45), sec(120), true, sec(60), sec(60), 10, sec(3), 0},
		{"staging", config.StrategyGradual, []int{5, 20, 50, 75}, sec(45), sec(120), true, sec(60), sec(60), 10, sec(3), 0},
	}
	for _, c := range cases {
		r, err := Resolve(c.stage, nil, Flags{})
		if err != nil {
			t.Fatalf("%s: %v", c.stage, err)
		}
		if r.Strategy != c.want || !slices.Equal(r.Steps, c.steps) || r.Step != c.step || r.Bake != c.bake ||
			r.Strict != c.strict || r.MetricsDelay != c.delay || r.EvaluationWindow != c.eval || r.Concurrency != c.conc || r.PingSpacing != c.pingSpac || r.Watch != c.watch {
			t.Errorf("%s: %+v", c.stage, r)
		}
	}
}

func TestResolveGradualDefaults(t *testing.T) {
	r, err := Resolve("prod", nil, Flags{Strategy: "gradual"})
	if err != nil || !slices.Equal(r.Steps, []int{5, 20, 50, 75}) || r.Step != sec(45) || r.Bake != StrictDefaultBake {
		t.Fatalf("prod gradual: %+v %v", r, err)
	}
	if p := r.Policy(); !slices.Equal(p.Steps, []int{5, 20, 50, 75, 100}) || p.Interval != sec(45) {
		t.Fatalf("prod policy: %+v", p)
	}
	// a one-step gradual is what replaces the retired canary; a strict one bakes 120 s by default
	if c, err := Resolve("prod", nil, Flags{Strategy: "gradual", Steps: []int{10}}); err != nil || !slices.Equal(c.Steps, []int{10}) || c.Step != sec(45) || c.Bake != sec(120) {
		t.Fatalf("prod one-step gradual: %+v %v", c, err)
	}
	if b, err := Resolve("prod", nil, Flags{BakeSeconds: ip(120)}); err != nil || b.Bake != sec(120) {
		t.Fatalf("prod bake: %+v %v", b, err)
	}
	// bakeSeconds 0 turns the strict default off; a longer delay and window lift the default to what the bake must cover
	if b, err := Resolve("prod", nil, Flags{BakeSeconds: ip(0)}); err != nil || b.Bake != 0 {
		t.Fatalf("prod bake 0: %+v %v", b, err)
	}
	if b, err := Resolve("prod", nil, Flags{EvaluationSeconds: ip(120)}); err != nil || b.Bake != sec(180) {
		t.Fatalf("prod bake with a 120 s window: %+v %v", b, err)
	}
	r, err = Resolve("dev", nil, Flags{Strategy: "gradual"})
	if err != nil || r.Step > RelaxedMaxWait {
		t.Fatalf("dev gradual: %+v %v", r, err)
	}
	p := r.Policy()
	if p.Steps[len(p.Steps)-1] != 100 || p.Interval != r.Step {
		t.Fatalf("policy: %+v", p)
	}
}

func TestResolvePrecedence(t *testing.T) {
	pkl := &config.RolloutSettings{Strategy: "gradual", Steps: []int{20, 60}, StepSeconds: ip(200), BakeSeconds: ip(0), Concurrency: ip(5)}
	r, err := Resolve("prod", pkl, Flags{})
	if err != nil || r.Strategy != config.StrategyGradual || !slices.Equal(r.Steps, []int{20, 60}) || r.Step != sec(200) || r.Bake != 0 || r.Concurrency != 5 {
		t.Fatalf("pkl: %+v %v", r, err)
	}
	// flag over pkl
	r, err = Resolve("prod", pkl, Flags{Steps: []int{30, 70}, StepSeconds: ip(240), Concurrency: ip(7)})
	if err != nil || !slices.Equal(r.Steps, []int{30, 70}) || r.Step != sec(240) || r.Concurrency != 7 {
		t.Fatalf("flag: %+v %v", r, err)
	}
	// flag strategy overrides pkl strategy; strategy specific pkl values are ignored, general ones kept
	r, err = Resolve("dev", pkl, Flags{Strategy: "direct"})
	if err != nil || r.Strategy != config.StrategyDirect || r.Steps != nil || r.Concurrency != 5 {
		t.Fatalf("override: %+v %v", r, err)
	}
	// a trailing 100 is implicit
	r, err = Resolve("prod", nil, Flags{Strategy: "gradual", Steps: []int{10, 50, 100}})
	if err != nil || !slices.Equal(r.Steps, []int{10, 50}) {
		t.Fatalf("trailing 100: %+v %v", r, err)
	}
}

func TestResolveErrors(t *testing.T) {
	cases := []struct {
		name  string
		stage string
		pkl   *config.RolloutSettings
		flags Flags
		want  string
	}{
		{"typo flag", "dev", nil, Flags{Strategy: "canry"}, `unknown rollout strategy "canry"`},
		{"retired canary flag", "dev", nil, Flags{Strategy: "canary"}, "canary strategy was retired: use gradual"},
		{"retired canary flag in prod", "prod", nil, Flags{Strategy: "canary"}, "--rollout: the canary strategy was retired"},
		{"retired canary pkl", "prod", &config.RolloutSettings{Strategy: "canary"}, Flags{}, "rollout.strategy: the canary strategy was retired"},
		{"retired canary names rollback", "dev", nil, Flags{Strategy: "canary"}, "run rollback"},
		{"retired canary pkl, flag gradual", "prod", &config.RolloutSettings{Strategy: "canary"}, Flags{Strategy: "gradual"}, "canary strategy was retired"},
		{"case flag", "dev", nil, Flags{Strategy: "Direct"}, "unknown rollout strategy"},
		{"typo pkl", "dev", &config.RolloutSettings{Strategy: "gradul"}, Flags{}, "rollout.strategy"},
		{"concurrency 0", "dev", nil, Flags{Concurrency: ip(0)}, "--concurrency must be between 1 and 25"},
		{"concurrency 26", "dev", nil, Flags{Concurrency: ip(26)}, "between 1 and 25"},
		{"pkl concurrency", "dev", &config.RolloutSettings{Concurrency: ip(30)}, Flags{}, "concurrency"},
		{"steps with direct", "dev", nil, Flags{Steps: []int{10}}, "does not apply to the direct"},
		{"bake with direct", "dev", nil, Flags{BakeSeconds: ip(120)}, "does not apply to the direct"},
		{"pkl steps with direct", "dev", &config.RolloutSettings{Strategy: "direct", Steps: []int{10}}, Flags{}, "does not apply"},
		{"steps not increasing", "prod", nil, Flags{Strategy: "gradual", Steps: []int{50, 10}}, "strictly increasing"},
		{"prod window 30", "prod", nil, Flags{EvaluationSeconds: ip(30)}, "evaluation window must be at least 60 s"},
		{"prod delay 30", "prod", nil, Flags{MetricsDelaySeconds: ip(30)}, "metrics delay must be at least 60 s"},
		{"prod gradual hold below a poll", "prod", nil, Flags{StepSeconds: ip(10)}, "at least one poll interval"},
		{"prod bake short", "prod", nil, Flags{Strategy: "gradual", BakeSeconds: ip(60)}, "bake"},
		{"dev watch over the wait limit", "dev", nil, Flags{WatchSeconds: ip(61)}, "no wait may exceed"},
		{"dev wait over 60", "dev", nil, Flags{Strategy: "gradual", StepSeconds: ip(90), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)}, "no wait may exceed"},
		{"dev total over 240", "dev", nil, Flags{Strategy: "gradual", Steps: []int{10, 20, 50, 75, 90}, StepSeconds: ip(60), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)}, "in total"},
		{"dev window 0", "dev", nil, Flags{Strategy: "gradual", EvaluationSeconds: ip(0), StepSeconds: ip(30), MetricsDelaySeconds: ip(30)}, "evaluation window"},
		{"negative", "dev", nil, Flags{WatchSeconds: ip(-1)}, "cannot be negative"},
		{"threshold", "dev", nil, Flags{ErrorThreshold: fp(2)}, "error threshold"},
	}
	for _, c := range cases {
		_, err := Resolve(c.stage, c.pkl, c.flags)
		if err == nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
}

// The 5-stage plan of prod (steps 5, 20, 50, 75 with a 45 s hold = 180 s) fits the total of dev and feature (240 s), and so does
// the limit itself; every single wait stays at 60 s at most.
func TestResolveDevAllowsTheFiveStagePlan(t *testing.T) {
	for _, stage := range []string{"dev", "feature"} {
		r, err := Resolve(stage, nil, Flags{Strategy: "gradual", Steps: []int{5, 20, 50, 75}, StepSeconds: ip(45)})
		if err != nil || len(r.Steps) != 4 || r.Step != sec(45) {
			t.Fatalf("%s 5-stage plan: %+v %v", stage, r, err)
		}
		// exactly the total limit (4 x 60 s) passes; one more stage does not
		if _, err = Resolve(stage, nil, Flags{Strategy: "gradual", Steps: []int{5, 20, 50, 75}, StepSeconds: ip(60)}); err != nil {
			t.Fatalf("%s total at the limit: %v", stage, err)
		}
		if _, err = Resolve(stage, nil, Flags{Strategy: "gradual", Steps: []int{5, 20, 50, 75, 90}, StepSeconds: ip(60)}); err == nil || !strings.Contains(err.Error(), "in total") {
			t.Fatalf("%s over the total: %v", stage, err)
		}
	}
}

func TestResolveRelaxedAllowsShortWaits(t *testing.T) {
	r, err := Resolve("dev", nil, Flags{Strategy: "gradual", EvaluationSeconds: ip(5), MetricsDelaySeconds: ip(5)})
	if err != nil || r.EvaluationWindow != sec(5) || r.MetricsDelay != sec(5) {
		t.Fatalf("%+v %v", r, err)
	}
	r, err = Resolve("dev", nil, Flags{WatchSeconds: ip(60), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)})
	if err != nil || r.Watch != sec(60) {
		t.Fatalf("watch: %+v %v", r, err)
	}
	// the prod defaults are valid in prod and pass in a custom strict setup
	if _, err = Resolve("prod", &config.RolloutSettings{Strategy: "gradual", EvaluationSeconds: ip(90)}, Flags{}); err != nil {
		t.Fatal(err)
	}
}

func TestClassifyTraffic(t *testing.T) {
	cases := []struct {
		dp   int
		inv  float64
		min  float64
		want model.TrafficClass
	}{
		{0, 1000, 50, model.TrafficLow}, {5, 49, 50, model.TrafficLow}, {5, 50, 50, model.TrafficWithTraffic},
		{1, 0, 0, model.TrafficWithTraffic},
	}
	for _, c := range cases {
		if got := ClassifyTraffic(c.dp, c.inv, c.min); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
}

func TestBuildPlan(t *testing.T) {
	hi, lo := model.TrafficWithTraffic, model.TrafficLow
	oneStep, _ := Resolve("prod", nil, Flags{Strategy: "gradual", Steps: []int{10}})
	devOneStep, _ := Resolve("dev", nil, Flags{Strategy: "gradual", Steps: []int{10}})
	devGradual, _ := Resolve("dev", nil, Flags{Strategy: "gradual"})
	gradual, _ := Resolve("prod", nil, Flags{Strategy: "gradual", BakeSeconds: ip(180)})
	direct, _ := Resolve("dev", nil, Flags{WatchSeconds: ip(0)})
	prod, _ := Resolve("prod", nil, Flags{})
	watch, _ := Resolve("dev", nil, Flags{WatchSeconds: ip(60), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)})
	cases := []struct {
		name     string
		cfg      Rollout
		traffic  map[string]model.TrafficClass
		strategy config.Strategy
		degraded bool
		stages   int
		window   bool
		low      []string
		bake     time.Duration
	}{
		{"direct", direct, map[string]model.TrafficClass{"a": hi}, config.StrategyDirect, false, 0, false, nil, 0},
		{"prod default", prod, map[string]model.TrafficClass{"a": hi, "b": lo}, config.StrategyGradual, false, 4, true, []string{"b"}, sec(120)},
		{"one-step gradual with traffic", oneStep, map[string]model.TrafficClass{"a": hi, "b": lo}, config.StrategyGradual, false, 1, true, []string{"b"}, sec(120)},
		// A strict stage (prod) never degrades: no function with traffic runs the full stages, judged by the healthcheck, with no
		// bake; every stage still reads CloudWatch (any error of the new version fails it). Dev and feature still degrade to direct.
		{"prod one-step all low", oneStep, map[string]model.TrafficClass{"a": lo, "b": ""}, config.StrategyGradual, false, 1, true, []string{"a", "b"}, 0},
		{"prod one-step none", oneStep, nil, config.StrategyGradual, false, 1, true, nil, 0},
		{"dev one-step all low", devOneStep, map[string]model.TrafficClass{"a": lo, "b": ""}, config.StrategyDirect, true, 0, false, []string{"a", "b"}, 0},
		{"dev one-step none", devOneStep, nil, config.StrategyDirect, true, 0, false, nil, 0},
		{"prod default all low", prod, map[string]model.TrafficClass{"a": lo}, config.StrategyGradual, false, 4, true, []string{"a"}, 0},
		{"dev gradual all low", devGradual, map[string]model.TrafficClass{"a": lo}, config.StrategyDirect, true, 0, false, []string{"a"}, 0},
		{"gradual", gradual, map[string]model.TrafficClass{"a": hi}, config.StrategyGradual, false, 4, true, nil, sec(180)},
		{"gradual all low", gradual, map[string]model.TrafficClass{"a": lo}, config.StrategyGradual, false, 4, true, []string{"a"}, 0},
		{"direct watch traffic", watch, map[string]model.TrafficClass{"a": hi}, config.StrategyDirect, false, 0, true, nil, 0},
		{"direct watch low", watch, map[string]model.TrafficClass{"a": lo}, config.StrategyDirect, false, 0, false, []string{"a"}, 0},
		{"direct watch mixed", watch, map[string]model.TrafficClass{"a": hi, "b": lo}, config.StrategyDirect, false, 0, true, []string{"b"}, 0},
		{"direct watch not measured", watch, map[string]model.TrafficClass{"a": lo, "b": ""}, config.StrategyDirect, false, 0, false, []string{"a", "b"}, 0},
	}
	wantWatch := map[string]time.Duration{"direct watch traffic": sec(60), "direct watch mixed": sec(60), "direct watch not measured": sec(60)}
	for _, c := range cases {
		p, err := Default{}.Resolve(Input{Config: c.cfg, Traffic: c.traffic})
		if strings.HasPrefix(c.name, "direct watch") && p.Watch != wantWatch[c.name] {
			t.Errorf("%s: watch %s, want %s (only a function with traffic or not measured keeps it)", c.name, p.Watch, wantWatch[c.name])
		}
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if p.Strategy != c.strategy || p.Degraded != c.degraded || len(p.Stages) != c.stages || p.MetricsWindow != c.window ||
			!slices.Equal(p.LowTraffic, c.low) || p.Bake != c.bake {
			t.Errorf("%s: %+v", c.name, p)
		}
		if p.Degraded && p.Reason == "" {
			t.Errorf("%s: degraded without a reason", c.name)
		}
		if p.FinalPings != FinalPings {
			t.Errorf("%s: pings", c.name)
		}
	}
	if p, _ := Build(oneStep, map[string]model.TrafficClass{"a": hi}); p.Stages[0] != (Stage{Percent: 10, Hold: sec(45), Window: true}) {
		t.Errorf("stage: %+v", p.Stages)
	}
	if _, err := Build(Rollout{}, nil); err == nil {
		t.Error("empty rollout accepted")
	}
}

// A one-step gradual (the replacement of the retired canary) is allowed in dev and feature with every wait <= 60 s.
func TestOneStepGradualIsAllowedInDevWithShortWaits(t *testing.T) {
	for _, stage := range []string{"dev", "feature"} {
		r, err := Resolve(stage, nil, Flags{Strategy: "gradual", Steps: []int{10}})
		if err != nil || r.Step != sec(45) || !slices.Equal(r.Steps, []int{10}) {
			t.Fatalf("%s default one-step gradual: %+v %v", stage, r, err)
		}
		if _, err = Resolve(stage, &config.RolloutSettings{Strategy: "gradual", Steps: []int{10}, StepSeconds: ip(60), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)}, Flags{}); err != nil {
			t.Fatalf("%s pkl one-step gradual 60 s: %v", stage, err)
		}
		if _, err = Resolve(stage, nil, Flags{Strategy: "gradual", Steps: []int{10}, StepSeconds: ip(61), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)}); err == nil {
			t.Fatalf("%s: a 61 s wait was accepted", stage)
		}
	}
}

// The hold of a stage polls CloudWatch (default 15 s, pollSeconds) and the hold is its cap; the plan carries the poll, the
// minimum and the stage rule for the cap: strict fails closed, dev and feature judge by the pings.
func TestPollIntervalCapAndStrictRule(t *testing.T) {
	traffic := map[string]model.TrafficClass{"a": model.TrafficWithTraffic}
	for stage, relaxed := range map[string]bool{"dev": true, "feature": true, "prod": false, "staging": false} {
		r, err := Resolve(stage, nil, Flags{Strategy: "gradual", Steps: []int{10}})
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		p, err := Build(r, traffic)
		if err != nil {
			t.Fatal(err)
		}
		if p.PollInterval != sec(15) || p.MinInvocations != 50 || p.Strict == relaxed {
			t.Errorf("%s: poll %s min %v strict %v", stage, p.PollInterval, p.MinInvocations, p.Strict)
		}
		if len(p.Stages) != 1 || p.Stages[0].Hold != r.Step {
			t.Errorf("%s: the cap is the hold of the step: %+v", stage, p.Stages)
		}
	}
	r, err := Resolve("dev", &config.RolloutSettings{PollSeconds: ip(5)}, Flags{Strategy: "gradual"})
	if err != nil || r.PollInterval != sec(5) {
		t.Fatalf("pollSeconds: %v %+v", err, r)
	}
	if _, err := Resolve("dev", &config.RolloutSettings{PollSeconds: ip(0)}, Flags{Strategy: "gradual"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("pollSeconds 0: %v", err)
	}
	if _, err := Resolve("dev", &config.RolloutSettings{Strategy: "direct", PollSeconds: ip(5)}, Flags{}); !errors.Is(err, ErrInvalid) {
		t.Errorf("pollSeconds with direct: %v", err)
	}
	// Dev keeps its limits: the cap (the hold) may not exceed 60 s, a poll interval above it is refused too.
	if _, err := Resolve("dev", &config.RolloutSettings{PollSeconds: ip(61)}, Flags{Strategy: "gradual"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a poll above the dev wait limit: %v", err)
	}
}

// The traffic lookback is its own setting, independent of the window flags and not a wait: default 300 s, minimum 180 s,
// gradual only, and the dev limits of the waits do not apply to it.
func TestTrafficLookback(t *testing.T) {
	r, err := Resolve("dev", nil, Flags{Strategy: "gradual"})
	if err != nil || r.TrafficLookback != sec(300) || r.Policy().TrafficLookback != sec(300) {
		t.Fatalf("default: %v %+v", err, r)
	}
	// The window flags do not change it.
	r, err = Resolve("dev", nil, Flags{Strategy: "gradual", EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)})
	if err != nil || r.TrafficLookback != sec(300) {
		t.Fatalf("window flags: %v %+v", err, r)
	}
	// A lookback above the dev wait limit (60 s) and the total (120 s) is fine: it is a read.
	r, err = Resolve("dev", &config.RolloutSettings{TrafficLookbackSeconds: ip(600)}, Flags{Strategy: "gradual"})
	if err != nil || r.TrafficLookback != sec(600) {
		t.Fatalf("600 s: %v %+v", err, r)
	}
	r, err = Resolve("prod", nil, Flags{Strategy: "gradual", TrafficLookbackSeconds: ip(180)})
	if err != nil || r.TrafficLookback != sec(180) {
		t.Fatalf("flag 180: %v %+v", err, r)
	}
	for _, f := range []Flags{{Strategy: "gradual", TrafficLookbackSeconds: ip(179)}, {Strategy: "direct", TrafficLookbackSeconds: ip(300)}} {
		if _, err := Resolve("dev", nil, f); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", f, err)
		}
	}
	// Direct has none.
	if r, _ := Resolve("dev", nil, Flags{Strategy: "direct"}); r.TrafficLookback != 0 || r.Policy().TrafficLookback != 0 {
		t.Errorf("direct: %+v", r)
	}
}

// Regression of the old gap: the classification used to ask the blue version for only minInvocations over the lookback
// (50 in 300 s is 0.17 rps), while the reference stage of a strict plan (10 percent, 120 s cap) needs about 11.1 rps (rps_95) for the NEW
// version to reach minInvocations. Every blue rate between those was classified with traffic, entered the rollout and failed closed.
// Now it is low traffic (healthcheck only) and the plan keeps its stages (a strict stage never degrades to direct), with every
// stage reading CloudWatch and no bake.
func TestClassificationRequiresARateThatCanBeFeasible(t *testing.T) {
	r, err := Resolve("prod", nil, Flags{Strategy: "gradual", Steps: []int{10}})
	if err != nil {
		t.Fatal(err)
	}
	required := RequiredBlueInvocationsReference(r.TrafficLookback, r.MinInvocations)
	if required != 3331 {
		t.Fatalf("required %v invocations in %s, want 3331", required, r.TrafficLookback)
	}
	dp := int(r.TrafficLookback / time.Minute)
	for _, rps := range []float64{50 / r.TrafficLookback.Seconds(), 1, 5, 8, 11} {
		inv := rps * r.TrafficLookback.Seconds()
		got := ClassifyTraffic(dp, inv, required)
		if got != model.TrafficLow {
			t.Errorf("%.2f rps (%.0f invocations): classified %s, want low", rps, inv, got)
		}
		p, _ := Build(r, map[string]model.TrafficClass{"a": got})
		if p.Degraded || p.Strategy != config.StrategyGradual || len(p.Stages) == 0 || !p.MetricsWindow || p.Bake != 0 || p.Judge["a"] != JudgeHealthcheck {
			t.Errorf("%.2f rps: plan %+v, want the full stages (strict stage never degrades), reading CloudWatch, judged by the healthcheck", rps, p)
		}
	}
	// 5 rps in particular.
	if got := ClassifyTraffic(dp, 5*r.TrafficLookback.Seconds(), required); got != model.TrafficLow {
		t.Errorf("5 rps: %s", got)
	}
	// Just above the threshold it enters the rollout and the stage is feasible with 95% probability.
	if got := ClassifyTraffic(dp, required, required); got != model.TrafficWithTraffic {
		t.Errorf("at the threshold: %s", got)
	}
	p, _ := Build(r, map[string]model.TrafficClass{"a": model.TrafficWithTraffic})
	if p.Degraded || p.Strategy != config.StrategyGradual || p.Judge["a"] != JudgeMetrics {
		t.Errorf("with traffic: %+v", p)
	}
}

// The rps_95 rule applies to strict stages only (Rollout.Strict). Dev and feature keep minInvocations as the requirement:
// their caps are at most 60 s, below the 64 s ingestion latency, so the rule would be infinite there. A blue rate between
// minInvocations and the prod threshold (100 invocations in the lookback) has traffic and enters the rollout in dev and
// feature, and is low traffic (healthcheck only) in prod; 5 rps is low in prod and the threshold has traffic.
func TestClassificationRuleAppliesToStrictStagesOnly(t *testing.T) {
	for _, tc := range []struct {
		stage    string
		strict   bool
		strategy string
	}{{"dev", false, "gradual"}, {"feature", false, "gradual"}, {"prod", true, "gradual"}} {
		t.Run(tc.stage+"/"+tc.strategy, func(t *testing.T) {
			r, err := Resolve(tc.stage, nil, Flags{Strategy: tc.strategy})
			if err != nil {
				t.Fatal(err)
			}
			pol := r.Policy()
			if pol.Strict != tc.strict {
				t.Fatalf("Policy().Strict = %v, want %v", pol.Strict, tc.strict)
			}
			required := r.MinInvocations
			if pol.Strict {
				required = RequiredBlueInvocationsReference(r.TrafficLookback, r.MinInvocations)
			}
			dp := int(r.TrafficLookback / time.Minute)
			want := model.TrafficWithTraffic
			if tc.strict {
				want = model.TrafficLow
			}
			if got := ClassifyTraffic(dp, 100, required); got != want {
				t.Errorf("100 invocations: %s, want %s (required %v)", got, want, required)
			}
			if got := ClassifyTraffic(dp, 49, required); got != model.TrafficLow {
				t.Errorf("49 invocations: %s", got)
			}
			if tc.strict {
				if got := ClassifyTraffic(dp, 5*r.TrafficLookback.Seconds(), required); got != model.TrafficLow {
					t.Errorf("5 rps: %s", got)
				}
				if got := ClassifyTraffic(dp, required, required); got != model.TrafficWithTraffic {
					t.Errorf("at the threshold: %s", got)
				}
			}
			p, _ := Build(r, map[string]model.TrafficClass{"a": model.TrafficLow})
			// Low traffic degrades to direct on dev and feature only; a strict stage keeps the stages.
			if p.Degraded == tc.strict || (p.Strategy == config.StrategyDirect) == tc.strict {
				t.Errorf("%s: low traffic plan degraded = %v, strategy %s", tc.stage, p.Degraded, p.Strategy)
			}
			p, _ = Build(r, map[string]model.TrafficClass{"a": want})
			if p.Degraded || p.Strategy != config.StrategyGradual {
				t.Errorf("%s: plan degraded = %v for %s", tc.stage, p.Degraded, want)
			}
		})
	}
}

// One valid override per stage kind, and the precedence flag > pkl > default on the progressive plan.
func TestResolveProgressiveOverrides(t *testing.T) {
	r, err := Resolve("prod", nil, Flags{Steps: []int{10, 50, 100}, StepSeconds: ip(60)})
	if err != nil || r.Strategy != config.StrategyGradual || !slices.Equal(r.Steps, []int{10, 50}) || r.Step != sec(60) {
		t.Fatalf("prod override: %+v %v", r, err)
	}
	pkl := &config.RolloutSettings{Steps: []int{30}, StepSeconds: ip(40)}
	if r, err = Resolve("prod", pkl, Flags{}); err != nil || !slices.Equal(r.Steps, []int{30}) || r.Step != sec(40) || r.Strategy != config.StrategyGradual {
		t.Fatalf("pkl over default: %+v %v", r, err)
	}
	if r, err = Resolve("prod", pkl, Flags{Steps: []int{20}, StepSeconds: ip(50)}); err != nil || !slices.Equal(r.Steps, []int{20}) || r.Step != sec(50) {
		t.Fatalf("flag over pkl: %+v %v", r, err)
	}
	// the dev watch can be turned off or changed with the existing flag
	if r, err = Resolve("dev", nil, Flags{WatchSeconds: ip(0)}); err != nil || r.Watch != 0 {
		t.Fatalf("--rollout-watch-seconds 0: %+v %v", r, err)
	}
	// the pkl strategy direct stays valid in dev and feature
	for _, stage := range []string{"dev", "feature"} {
		if r, err = Resolve(stage, &config.RolloutSettings{Strategy: "direct"}, Flags{}); err != nil || r.Strategy != config.StrategyDirect {
			t.Fatalf("pkl direct in %s: %+v %v", stage, r, err)
		}
	}
}

// Direct is refused on a strict stage whatever its origin, and the default prod plan passes.
func TestResolveDirectOriginProd(t *testing.T) {
	pklDirect := &config.RolloutSettings{Strategy: "direct"}
	for _, stage := range []string{"prod", "staging"} {
		if _, err := Resolve(stage, nil, Flags{Strategy: "direct"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "--rollout direct is not allowed") {
			t.Errorf("%s flag origin: %v", stage, err)
		}
		if _, err := Resolve(stage, pklDirect, Flags{}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "service.pkl rollout.strategy direct is not allowed") {
			t.Errorf("%s pkl origin: %v", stage, err)
		}
	}
	// the flag overrides a pkl direct: gradual is fine
	if r, err := Resolve("prod", pklDirect, Flags{Strategy: "gradual"}); err != nil || r.Strategy != config.StrategyGradual {
		t.Errorf("flag gradual over pkl direct: %+v %v", r, err)
	}
	if r, err := Resolve("prod", nil, Flags{}); err != nil || r.Strategy != config.StrategyGradual {
		t.Errorf("default prod plan: %+v %v", r, err)
	}
}

// The direct watch accepts any value >= 0; the bake keeps its delay + window rule.
func TestResolveDirectWatchAnyValue(t *testing.T) {
	for _, secsV := range []int{0, 30, 60} {
		r, err := Resolve("dev", nil, Flags{WatchSeconds: ip(secsV)})
		if err != nil || r.Watch != sec(secsV) {
			t.Errorf("dev watch %d: %+v %v", secsV, r, err)
		}
	}
	// direct only exists in relaxed stages, whose limits (60 s per wait) still apply: 60 s is the largest valid watch and
	// 61 s is refused by THAT rule, not by a watch-vs-window rule.
	if _, err := Resolve("dev", nil, Flags{WatchSeconds: ip(61)}); err == nil || !strings.Contains(err.Error(), "no wait may exceed") {
		t.Errorf("dev watch 61: %v", err)
	}
	if _, err := Resolve("dev", nil, Flags{Strategy: "gradual", BakeSeconds: ip(30)}); err == nil || !strings.Contains(err.Error(), "bake") {
		t.Errorf("bake rule: %v", err)
	}
}

// The prod validations, refused before anything is deployed.
func TestResolveProdValidations(t *testing.T) {
	cases := []struct {
		name  string
		stage string
		flags Flags
		want  string
	}{
		{"prod direct", "prod", Flags{Strategy: "direct"}, "--rollout direct is not allowed"},
		{"staging direct", "staging", Flags{Strategy: "direct"}, "--rollout direct is not allowed"},
		{"prod no intermediate step", "prod", Flags{Steps: []int{100}}, "needs at least one step below 100"},
		{"prod hold under 30 s", "prod", Flags{Strategy: "gradual", StepSeconds: ip(29)}, "at least 30s"},
		{"prod hold under a poll", "prod", Flags{StepSeconds: ip(10)}, "poll interval"},
	}
	for _, c := range cases {
		_, err := Resolve(c.stage, nil, c.flags)
		if err == nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
	if _, err := Resolve("prod", nil, Flags{StepSeconds: ip(30)}); err != nil {
		t.Errorf("30 s hold in prod: %v", err)
	}
	// dev keeps its limits and the default direct + 60 s watch fits them
	r, err := Resolve("dev", nil, Flags{})
	if err != nil || r.Watch != sec(60) {
		t.Fatalf("dev default: %+v %v", r, err)
	}
	if _, err := Resolve("dev", nil, Flags{WatchSeconds: ip(61)}); err == nil {
		t.Error("a 61 s watch accepted in dev")
	}
}

// The healthcheck interval of dev and feature is 20 s (prod keeps 30 s); the watch is 60 s.
func TestDefaultHealthcheckInterval(t *testing.T) {
	for stage, want := range map[string]time.Duration{"dev": sec(20), "feature": sec(20), "prod": sec(30)} {
		r, err := Resolve(stage, nil, Flags{})
		if err != nil || r.PingInterval != want {
			t.Errorf("%s: %v %v", stage, r.PingInterval, err)
		}
	}
}

// A step list that ends in 100 loses that trailing 100 (it is implicit); a 100 anywhere else is not a step below 100.
func TestResolveRefusesAHundredPercentStepThatIsNotTheTrailingOne(t *testing.T) {
	for _, steps := range [][]int{{100, 100}, {50, 100, 100}, {100, 50}} {
		_, err := Resolve("prod", nil, Flags{Strategy: "gradual", Steps: steps})
		if err == nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "strictly increasing percentages below 100") {
			t.Errorf("steps %v: err = %v", steps, err)
		}
	}
	if r, err := Resolve("prod", nil, Flags{Strategy: "gradual", Steps: []int{50, 99, 100}}); err != nil || !slices.Equal(r.Steps, []int{50, 99}) {
		t.Fatalf("a trailing 100 is implicit: %+v %v", r, err)
	}
}

// The bake counts in the 240 s of checks of dev and feature, and a bake must be zero or cover the delay plus the window exactly.
func TestResolveBakeLimits(t *testing.T) {
	gradual := func(stage string, f Flags) error {
		f.Strategy = "gradual"
		_, err := Resolve(stage, nil, f)
		return err
	}
	// dev: three stages of 60 s and a 60 s bake are exactly 240 s; one more stage is not
	if err := gradual("dev", Flags{Steps: []int{10, 20, 50}, StepSeconds: ip(60), BakeSeconds: ip(60)}); err != nil {
		t.Fatalf("dev total at the limit with a bake: %v", err)
	}
	if err := gradual("dev", Flags{Steps: []int{10, 20, 50, 75}, StepSeconds: ip(60), BakeSeconds: ip(60)}); err == nil || !strings.Contains(err.Error(), "in total") {
		t.Fatalf("dev total over the limit with a bake: %v", err)
	}
	// dev gradual: its default delay and window are 20 s each, so a bake of 40 s is the shortest one
	if err := gradual("dev", Flags{BakeSeconds: ip(40)}); err != nil {
		t.Fatalf("dev gradual bake = 20 s + 20 s: %v", err)
	}
	if err := gradual("dev", Flags{BakeSeconds: ip(39)}); err == nil || !strings.Contains(err.Error(), "bake") {
		t.Fatalf("dev gradual bake below 40 s: %v", err)
	}
	// prod: delay + window = 120 s; a bake of exactly that passes, one second less does not
	if err := gradual("prod", Flags{BakeSeconds: ip(120)}); err != nil {
		t.Fatalf("prod bake = delay + window: %v", err)
	}
	if err := gradual("prod", Flags{BakeSeconds: ip(119)}); err == nil || !strings.Contains(err.Error(), "bake") {
		t.Fatalf("prod bake below delay + window: %v", err)
	}
}

// A rollout block with several independent mistakes reports all of them at once, each naming the setting and the fix, and the
// error (and every problem in it) still matches ErrInvalid.
func TestResolveReportsEveryProblem(t *testing.T) {
	cases := []struct {
		name  string
		stage string
		pkl   *config.RolloutSettings
		flags Flags
		want  []string
	}{
		{"the three mistakes of a dev gradual block", "dev",
			&config.RolloutSettings{Strategy: "gradual", Steps: []int{10}, StepSeconds: ip(120), BakeSeconds: ip(30), EvaluationSeconds: ip(20), MetricsDelaySeconds: ip(20), PingSpacingSeconds: ip(2)}, Flags{},
			[]string{
				"service.pkl rollout.pingSpacingSeconds does not apply to the gradual strategy: remove it (it only applies to direct)",
				"the bake (30s) must be zero or cover the metrics delay plus the evaluation window (40s): set service.pkl rollout.bakeSeconds to 0 or at least 40",
				`no wait may exceed 1m0s on this stage: the step is 2m0s, set service.pkl rollout.stepSeconds to at most 60`,
			}},
		{"prod block with flags and pkl mistakes", "prod",
			&config.RolloutSettings{Concurrency: ip(5), WatchSeconds: ip(30)}, Flags{StepSeconds: ip(10), Steps: []int{50, 10}},
			[]string{
				"service.pkl rollout.watchSeconds does not apply to the gradual strategy: remove it (it only applies to direct)",
				"--rollout-steps must be strictly increasing percentages below 100",
				"the hold of a step (10s) must be at least one poll interval (15s): raise --rollout-step-seconds to at least 15",
				"set --rollout-step-seconds to at least 30",
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Resolve(c.stage, c.pkl, c.flags)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			problems := Problems(err)
			if len(problems) != len(c.want) {
				t.Fatalf("%d problems, want %d:\n%v", len(problems), len(c.want), err)
			}
			for i, w := range c.want {
				if problems[i].Stage != c.stage || !strings.Contains(problems[i].Message, w) {
					t.Errorf("problem %d = %+v, want stage %s containing %q", i, problems[i], c.stage, w)
				}
			}
			var joined interface{ Unwrap() []error }
			if !errors.As(err, &joined) {
				t.Fatalf("err %T does not unwrap to its problems", err)
			}
			for _, e := range joined.Unwrap() {
				if !errors.Is(e, ErrInvalid) {
					t.Errorf("problem %v does not match ErrInvalid", e)
				}
			}
			if lines := strings.Split(err.Error(), "\n"); len(lines) != len(c.want)+1 || !strings.Contains(lines[0], "problems") {
				t.Errorf("message is not one header and one line per problem:\n%s", err)
			}
		})
	}
}

// Only the checks that make the rest meaningless stop early: one problem, the same message as before.
func TestResolveStopsEarlyOnlyWhenTheRestIsMeaningless(t *testing.T) {
	for _, c := range []struct {
		stage string
		pkl   *config.RolloutSettings
		flags Flags
	}{
		{"dev", &config.RolloutSettings{Strategy: "gradul", BakeSeconds: ip(-1)}, Flags{}},
		{"dev", nil, Flags{Strategy: "canry", StepSeconds: ip(999)}},
		{"prod", &config.RolloutSettings{Strategy: "direct", PingSpacingSeconds: ip(999)}, Flags{}},
	} {
		_, err := Resolve(c.stage, c.pkl, c.flags)
		if !errors.Is(err, ErrInvalid) || len(Problems(err)) != 1 || strings.Contains(err.Error(), "\n") {
			t.Errorf("%+v: err = %v, want exactly one problem", c, err)
		}
	}
}
