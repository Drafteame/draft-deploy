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
	}{
		{"dev", config.StrategyDirect, nil, 0, 0, false, sec(30), sec(30), 10, sec(3)},
		{"feature", config.StrategyDirect, nil, 0, 0, false, sec(30), sec(30), 10, sec(3)},
		{"prod", config.StrategyCanary, []int{10}, sec(120), 0, true, sec(60), sec(60), 10, sec(3)},
		{"staging", config.StrategyCanary, []int{10}, sec(120), 0, true, sec(60), sec(60), 10, sec(3)},
	}
	for _, c := range cases {
		r, err := Resolve(c.stage, nil, Flags{})
		if err != nil {
			t.Fatalf("%s: %v", c.stage, err)
		}
		if r.Strategy != c.want || !slices.Equal(r.Steps, c.steps) || r.Step != c.step || r.Bake != c.bake ||
			r.Strict != c.strict || r.MetricsDelay != c.delay || r.EvaluationWindow != c.eval || r.Concurrency != c.conc || r.PingSpacing != c.pingSpac {
			t.Errorf("%s: %+v", c.stage, r)
		}
	}
}

func TestResolveGradualDefaults(t *testing.T) {
	r, err := Resolve("prod", nil, Flags{Strategy: "gradual"})
	if err != nil || !slices.Equal(r.Steps, []int{10, 50}) || r.Step != sec(180) || r.Bake != sec(180) {
		t.Fatalf("prod gradual: %+v %v", r, err)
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
	r, err = Resolve("prod", pkl, Flags{Strategy: "direct"})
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
		{"case flag", "dev", nil, Flags{Strategy: "Direct"}, "unknown rollout strategy"},
		{"typo pkl", "dev", &config.RolloutSettings{Strategy: "gradul"}, Flags{}, "rollout.strategy"},
		{"concurrency 0", "dev", nil, Flags{Concurrency: ip(0)}, "--concurrency must be between 1 and 25"},
		{"concurrency 26", "dev", nil, Flags{Concurrency: ip(26)}, "between 1 and 25"},
		{"pkl concurrency", "dev", &config.RolloutSettings{Concurrency: ip(30)}, Flags{}, "concurrency"},
		{"steps with direct", "dev", nil, Flags{Steps: []int{10}}, "does not apply to the direct"},
		{"bake with canary", "prod", nil, Flags{Strategy: "canary", BakeSeconds: ip(120)}, "does not apply to the canary"},
		{"pkl steps with direct", "dev", &config.RolloutSettings{Strategy: "direct", Steps: []int{10}}, Flags{}, "does not apply"},
		{"canary two steps", "prod", nil, Flags{Strategy: "canary", Steps: []int{10, 50}}, "exactly one step"},
		{"steps not increasing", "prod", nil, Flags{Strategy: "gradual", Steps: []int{50, 10}}, "strictly increasing"},
		{"prod window 30", "prod", nil, Flags{EvaluationSeconds: ip(30)}, "evaluation window must be at least 60 s"},
		{"prod delay 30", "prod", nil, Flags{MetricsDelaySeconds: ip(30)}, "metrics delay must be at least 60 s"},
		{"prod hold short", "prod", nil, Flags{StepSeconds: ip(90)}, "must cover the metrics delay plus"},
		{"prod bake short", "prod", nil, Flags{Strategy: "gradual", BakeSeconds: ip(60)}, "bake"},
		{"prod watch short", "prod", nil, Flags{Strategy: "direct", WatchSeconds: ip(30)}, "watch"},
		{"dev wait over 60", "dev", nil, Flags{Strategy: "canary", StepSeconds: ip(90), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)}, "no wait may exceed"},
		{"dev total over 120", "dev", nil, Flags{Strategy: "gradual", Steps: []int{10, 20, 50}, StepSeconds: ip(60), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)}, "in total"},
		{"dev window 0", "dev", nil, Flags{Strategy: "canary", EvaluationSeconds: ip(0), StepSeconds: ip(30), MetricsDelaySeconds: ip(30)}, "evaluation window"},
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

func TestResolveRelaxedAllowsShortWaits(t *testing.T) {
	r, err := Resolve("dev", nil, Flags{Strategy: "canary", EvaluationSeconds: ip(5), MetricsDelaySeconds: ip(5)})
	if err != nil || r.Step != sec(10) {
		t.Fatalf("%+v %v", r, err)
	}
	r, err = Resolve("dev", nil, Flags{WatchSeconds: ip(60), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)})
	if err != nil || r.Watch != sec(60) {
		t.Fatalf("watch: %+v %v", r, err)
	}
	// the prod defaults are valid in prod and pass in a custom strict setup
	if _, err = Resolve("prod", &config.RolloutSettings{Strategy: "canary", EvaluationSeconds: ip(90)}, Flags{}); err != nil {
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
	canary, _ := Resolve("prod", nil, Flags{})
	gradual, _ := Resolve("prod", nil, Flags{Strategy: "gradual"})
	direct, _ := Resolve("dev", nil, Flags{})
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
		{"canary with traffic", canary, map[string]model.TrafficClass{"a": hi, "b": lo}, config.StrategyCanary, false, 1, true, []string{"b"}, 0},
		{"canary all low", canary, map[string]model.TrafficClass{"a": lo, "b": ""}, config.StrategyDirect, true, 0, false, []string{"a", "b"}, 0},
		{"canary none", canary, nil, config.StrategyDirect, true, 0, false, nil, 0},
		{"gradual", gradual, map[string]model.TrafficClass{"a": hi}, config.StrategyGradual, false, 2, true, nil, sec(180)},
		{"gradual all low", gradual, map[string]model.TrafficClass{"a": lo}, config.StrategyDirect, true, 0, false, []string{"a"}, 0},
		{"direct watch traffic", watch, map[string]model.TrafficClass{"a": hi}, config.StrategyDirect, false, 0, true, nil, 0},
		{"direct watch low", watch, map[string]model.TrafficClass{"a": lo}, config.StrategyDirect, false, 0, false, []string{"a"}, 0},
	}
	for _, c := range cases {
		p, err := Default{}.Resolve(Input{Config: c.cfg, Traffic: c.traffic})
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
	if p, _ := Build(canary, map[string]model.TrafficClass{"a": hi}); p.Stages[0] != (Stage{Percent: 10, Hold: sec(120), Window: true}) {
		t.Errorf("stage: %+v", p.Stages)
	}
	if _, err := Build(Rollout{}, nil); err == nil {
		t.Error("empty rollout accepted")
	}
}

// canary is allowed in dev and feature (so the canary path can be tested there) with every wait <= 60 s.
func TestCanaryIsAllowedInDevWithShortWaits(t *testing.T) {
	for _, stage := range []string{"dev", "feature"} {
		r, err := Resolve(stage, nil, Flags{Strategy: "canary"})
		if err != nil || r.Step != sec(60) || !slices.Equal(r.Steps, []int{10}) {
			t.Fatalf("%s default canary: %+v %v", stage, r, err)
		}
		if _, err = Resolve(stage, &config.RolloutSettings{Strategy: "canary", StepSeconds: ip(60), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)}, Flags{}); err != nil {
			t.Fatalf("%s pkl canary 60 s: %v", stage, err)
		}
		if _, err = Resolve(stage, nil, Flags{Strategy: "canary", StepSeconds: ip(61), EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)}); err == nil {
			t.Fatalf("%s: a 61 s wait was accepted", stage)
		}
	}
}

// The hold of a stage polls CloudWatch (default 15 s, pollSeconds) and the hold is its cap; the plan carries the poll, the
// minimum and the stage rule for the cap: strict fails closed, dev and feature are inconclusive.
func TestPollIntervalCapAndInconclusiveRule(t *testing.T) {
	traffic := map[string]model.TrafficClass{"a": model.TrafficWithTraffic}
	for stage, inconclusive := range map[string]bool{"dev": true, "feature": true, "prod": false, "staging": false} {
		r, err := Resolve(stage, nil, Flags{Strategy: "canary"})
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		p, err := Build(r, traffic)
		if err != nil {
			t.Fatal(err)
		}
		if p.PollInterval != sec(15) || p.MinInvocations != 50 || p.Inconclusive() != inconclusive || p.Strict == inconclusive {
			t.Errorf("%s: poll %s min %v strict %v", stage, p.PollInterval, p.MinInvocations, p.Strict)
		}
		if len(p.Stages) != 1 || p.Stages[0].Hold != r.Step {
			t.Errorf("%s: the cap is the hold of the step: %+v", stage, p.Stages)
		}
	}
	r, err := Resolve("dev", &config.RolloutSettings{PollSeconds: ip(5)}, Flags{Strategy: "canary"})
	if err != nil || r.PollInterval != sec(5) {
		t.Fatalf("pollSeconds: %v %+v", err, r)
	}
	if _, err := Resolve("dev", &config.RolloutSettings{PollSeconds: ip(0)}, Flags{Strategy: "canary"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("pollSeconds 0: %v", err)
	}
	if _, err := Resolve("dev", &config.RolloutSettings{Strategy: "direct", PollSeconds: ip(5)}, Flags{}); !errors.Is(err, ErrInvalid) {
		t.Errorf("pollSeconds with direct: %v", err)
	}
	// Dev keeps its limits: the cap (the hold) may not exceed 60 s, a poll interval above it is refused too.
	if _, err := Resolve("dev", &config.RolloutSettings{PollSeconds: ip(61)}, Flags{Strategy: "canary"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a poll above the dev wait limit: %v", err)
	}
}

// The traffic lookback is its own setting, independent of the canary window flags and not a wait: default 300 s, minimum 180 s,
// canary and gradual only, and the dev limits of the waits do not apply to it.
func TestTrafficLookback(t *testing.T) {
	r, err := Resolve("dev", nil, Flags{Strategy: "canary"})
	if err != nil || r.TrafficLookback != sec(300) || r.Policy().TrafficLookback != sec(300) {
		t.Fatalf("default: %v %+v", err, r)
	}
	// The window flags do not change it.
	r, err = Resolve("dev", nil, Flags{Strategy: "canary", EvaluationSeconds: ip(30), MetricsDelaySeconds: ip(30)})
	if err != nil || r.TrafficLookback != sec(300) {
		t.Fatalf("window flags: %v %+v", err, r)
	}
	// A lookback above the dev wait limit (60 s) and the total (120 s) is fine: it is a read.
	r, err = Resolve("dev", &config.RolloutSettings{TrafficLookbackSeconds: ip(600)}, Flags{Strategy: "canary"})
	if err != nil || r.TrafficLookback != sec(600) {
		t.Fatalf("600 s: %v %+v", err, r)
	}
	r, err = Resolve("prod", nil, Flags{Strategy: "gradual", TrafficLookbackSeconds: ip(180)})
	if err != nil || r.TrafficLookback != sec(180) {
		t.Fatalf("flag 180: %v %+v", err, r)
	}
	for _, f := range []Flags{{Strategy: "canary", TrafficLookbackSeconds: ip(179)}, {Strategy: "direct", TrafficLookbackSeconds: ip(300)}} {
		if _, err := Resolve("dev", nil, f); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", f, err)
		}
	}
	// Direct has none.
	if r, _ := Resolve("dev", nil, Flags{Strategy: "direct"}); r.TrafficLookback != 0 || r.Policy().TrafficLookback != 0 {
		t.Errorf("direct: %+v", r)
	}
}

// KNOWN LIMITATION (STRATEGIES.md, "Early decision"): minInvocations applies to the NEW version, which at the stage percentage
// receives only that share of the traffic. A function with 100 invocations per minute in total gets about 10 per minute at
// 10 percent, so with minInvocations 50 the new version can NEVER reach the minimum within the cap (60 s in dev, 120 s in
// prod): dev ends inconclusive, prod fails closed. The owner decides whether to scale minInvocations by the percentage.
func TestKnownLimitationMinInvocationsNeverReachedAtTenPercent(t *testing.T) {
	const perMinute = 100.0
	for _, stage := range []string{"dev", "prod"} {
		r, err := Resolve(stage, nil, Flags{Strategy: "canary"})
		if err != nil {
			t.Fatal(err)
		}
		p, _ := Build(r, map[string]model.TrafficClass{"a": model.TrafficWithTraffic})
		st := p.Stages[0]
		onNew := perMinute * float64(st.Percent) / 100 * st.Hold.Minutes()
		if onNew >= p.MinInvocations {
			t.Errorf("%s: %.0f invocations of the new version within the %s cap reach %.0f: the limitation no longer holds", stage, onNew, st.Hold, p.MinInvocations)
		}
		// What it takes to reach it: the total traffic per minute the function must have.
		need := p.MinInvocations / (float64(st.Percent) / 100 * st.Hold.Minutes())
		if need <= perMinute {
			t.Errorf("%s: needs %.0f per minute", stage, need)
		}
	}
}

// Documents the gap between the classification and the feasibility condition (no decision changes): the classification
// only asks the blue version for minInvocations over the whole lookback (50 in 300 s is 0.17 rps), while a prod canary at
// 10% with a 120 s cap needs about 8.9 rps for the NEW version to reach minInvocations (bucket-complete ingestion, 64 s).
func TestKnownLimitationClassificationAcceptsRatesThatCannotBeFeasible(t *testing.T) {
	r, err := Resolve("prod", nil, Flags{Strategy: "canary"})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := Build(r, map[string]model.TrafficClass{"a": model.TrafficWithTraffic})
	st := p.Stages[0]
	needed := minFeasibleRPS(st.Percent, st.Hold, IngestionBucketCompleteP95, p.MinInvocations)

	// The lowest blue rate the classification accepts: minInvocations over the lookback, in 1-minute buckets.
	lowest := p.MinInvocations / r.TrafficLookback.Seconds()
	for _, rps := range []float64{lowest, 1, 5, 8} {
		got := ClassifyTraffic(int(r.TrafficLookback/time.Minute), rps*r.TrafficLookback.Seconds(), p.MinInvocations)
		if got != model.TrafficWithTraffic {
			t.Fatalf("%.2f rps: classified %s, the gap no longer exists", rps, got)
		}
		if rps >= needed {
			t.Errorf("%.2f rps is feasible (needs %.2f): not a gap", rps, needed)
		}
	}
	if needed < 8.9 || needed > 9 {
		t.Errorf("needs %.2f rps, want about 8.93", needed)
	}
}
