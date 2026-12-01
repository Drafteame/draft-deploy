// Package strategy decides HOW a service rolls out in the recoverable mode: which strategy
// (direct, canary, gradual), with which waits, and, from the traffic class of its functions,
// what the executor actually does (a Plan). Everything here is pure: no AWS, no clock.
//
// Precedence of every setting: flag, then service.pkl (rollout block), then the default of the
// stage. A strategy that is unknown is an error, never a silent default. The minimums depend on
// the stage: prod (and any stage that is not dev or feature) is strict, dev and feature are
// relaxed so a test can run in about two minutes, and cap every wait at one minute.
package strategy

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
)

// ErrInvalid wraps every refusal of a rollout configuration.
var ErrInvalid = errors.New("invalid rollout configuration")

// FinalPings is how many pings the final check of a direct release makes (spaced PingSpacing).
const FinalPings = 3

// Relaxed limits of dev and feature (PLAN-mvp1 2.2).
const (
	RelaxedMaxWait  = 60 * time.Second
	RelaxedMaxTotal = 120 * time.Second
	// StrictMinWindow is the shortest evaluation window and metrics delay of a strict stage.
	StrictMinWindow = 60 * time.Second
)

// DefaultPoll is how often a stage hold reads CloudWatch (pollSeconds).
const DefaultPoll = 15 * time.Second

// Lookback of the traffic classification of the blue version (canary and gradual): a CloudWatch read, never a wait, so
// it does not count toward the limits of the waits of dev and feature.
const (
	DefaultTrafficLookback = 300 * time.Second
	MinTrafficLookback     = 180 * time.Second
)

// Flags are the rollout flags of `deploy` already parsed. nil / empty means "not given".
type Flags struct {
	Strategy               string
	Steps                  []int
	StepSeconds            *int
	BakeSeconds            *int
	WatchSeconds           *int
	EvaluationSeconds      *int
	MetricsDelaySeconds    *int
	TrafficLookbackSeconds *int
	Concurrency            *int
	ErrorThreshold         *float64
	MinInvocations         *float64
}

// MinStrictStageHold is the shortest dwell of a stage of a progressive plan in a strict stage (prod).
const MinStrictStageHold = 30 * time.Second

// Rollout is the effective, validated configuration of a deploy.
type Rollout struct {
	Strategy config.Strategy
	Stage    string
	// Strict is true for prod and every stage that is not dev or feature.
	Strict bool
	// Steps are the intermediate percentages (the final 100% is implicit); none for direct.
	Steps []int
	// Step is the hold of each intermediate step. Bake is the observation after 100%
	// (gradual). Watch is the observation after 100% of a direct release.
	Step, Bake, Watch time.Duration
	// EvaluationWindow and MetricsDelay are the CloudWatch window and the delay it needs.
	EvaluationWindow, MetricsDelay time.Duration
	// PingInterval spaces the pings of a hold or a watch; PingSpacing the final pings of a direct release.
	PingInterval, PingSpacing time.Duration
	// PollInterval is how often the hold of a stage reads CloudWatch to decide early; the hold is the cap.
	PollInterval time.Duration
	// TrafficLookback is the lookback of the traffic classification of the blue version (0 for direct).
	TrafficLookback time.Duration
	ErrorThreshold  float64
	MinInvocations  float64
	Concurrency     int
}

// IsStrict tells the stages with the strict minimums: everything but dev and feature.
func IsStrict(stage string) bool { return stage != "dev" && stage != "feature" }

// DefaultStrategy is direct (with a watch) in dev and feature, and the progressive plan (gradual) elsewhere: prod rolls out
// 5, 20, 50, 75 and 100 percent. The executor degrades a staged plan to direct when no function has traffic, see Build in plan.go.
func DefaultStrategy(stage string) config.Strategy {
	if IsStrict(stage) {
		return config.StrategyGradual
	}
	return config.StrategyDirect
}

// Defaults of the progressive plan (gradual) and of the watch of dev and feature.
var (
	// DefaultProdSteps are the intermediate stages of the progressive plan; the 100% that ends it is implicit.
	DefaultProdSteps = []int{5, 20, 50, 75}
	// DefaultProdStageHold is the dwell of each stage of the progressive plan in a strict stage.
	DefaultProdStageHold = 45 * time.Second
	// DefaultRelaxedWatch is the observation after 100% of a direct release in dev and feature.
	DefaultRelaxedWatch = 60 * time.Second
	// DefaultRelaxedPingInterval spaces the healthchecks of the watch (and of the holds) in dev and feature.
	DefaultRelaxedPingInterval = 20 * time.Second
)

func secs(n int) time.Duration { return time.Duration(n) * time.Second }

// defaults is the starting point of a strategy on a stage, before the pkl and the flags.
func defaults(st config.Strategy, strict bool) Rollout {
	base := deployer.DefaultRolloutConfig()
	r := Rollout{
		Strategy: st, Strict: strict,
		ErrorThreshold: base.ErrorRateThreshold, MinInvocations: base.MinInvocations,
		Concurrency: config.DefaultConcurrency,
		PingSpacing: secs(3), PingInterval: secs(30), PollInterval: DefaultPoll,
		MetricsDelay: secs(60), EvaluationWindow: secs(60),
	}
	if !strict {
		r.MetricsDelay, r.EvaluationWindow = secs(30), secs(30)
		r.PingInterval = DefaultRelaxedPingInterval
		if st == config.StrategyDirect {
			r.Watch = DefaultRelaxedWatch
		}
	}
	if st != config.StrategyDirect {
		r.TrafficLookback = DefaultTrafficLookback
	}
	switch st {
	case config.StrategyCanary:
		r.Steps = []int{10}
	case config.StrategyGradual:
		if strict {
			// The progressive plan: every stage dwells DefaultProdStageHold and the 100% step is the end of the plan (no bake).
			r.Steps, r.Step = append([]int(nil), DefaultProdSteps...), DefaultProdStageHold
		} else {
			r.Steps, r.Step, r.MetricsDelay, r.EvaluationWindow = []int{10, 50}, secs(45), secs(20), secs(20)
		}
	}
	return r
}

// Resolve merges the defaults of the stage, the `rollout` block of service.pkl (may be nil) and
// the flags, and validates the result. A setting that does not apply to the strategy (steps with
// direct, bake with canary) is an error when it comes from a flag or from a pkl whose strategy is
// the effective one; a pkl value meant for another strategy is ignored when a flag overrides it.
func Resolve(stage string, svc *config.RolloutSettings, f Flags) (Rollout, error) {
	if err := svc.Validate(); err != nil {
		return Rollout{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	pklStrategy := ""
	if svc != nil {
		pklStrategy = svc.Strategy
	}
	st := DefaultStrategy(stage)
	switch {
	case f.Strategy != "":
		parsed, err := config.ParseStrategy(f.Strategy)
		if err != nil {
			return Rollout{}, fmt.Errorf("%w: --rollout: %w", ErrInvalid, err)
		}
		st = parsed
	case pklStrategy != "":
		st = config.Strategy(pklStrategy) // validated above
	}
	// Direct is refused on a strict stage whatever its origin (flag or pkl), before anything is deployed.
	if st == config.StrategyDirect && IsStrict(stage) {
		origin := "service.pkl rollout.strategy"
		if f.Strategy != "" {
			origin = "--rollout"
		}
		return Rollout{}, invalid("%s direct is not allowed on stage %q: it rolls out progressively (gradual)", origin, stage)
	}
	r := defaults(st, IsStrict(stage))
	r.Stage = stage

	ignorePkl := svc != nil && pklStrategy != "" && config.Strategy(pklStrategy) != st
	// One setting from the pkl and from the flag: the flag wins; the name tells the source in errors.
	type setting struct {
		name     string
		pkl, flg *int
		dst      *time.Duration
		applies  bool
	}
	// p holds the pkl values that are specific to a strategy; the general ones (concurrency,
	// thresholds, ping interval) are read from svc whatever the strategy is.
	var general, p config.RolloutSettings
	if svc != nil {
		general = *svc
		if !ignorePkl {
			p = *svc
		}
	}
	windowed := st != config.StrategyDirect || (p.WatchSeconds != nil || f.WatchSeconds != nil)
	settings := []setting{
		{"stepSeconds", p.StepSeconds, f.StepSeconds, &r.Step, st != config.StrategyDirect},
		{"bakeSeconds", p.BakeSeconds, f.BakeSeconds, &r.Bake, st == config.StrategyGradual},
		{"watchSeconds", p.WatchSeconds, f.WatchSeconds, &r.Watch, st == config.StrategyDirect},
		{"evaluationSeconds", p.EvaluationSeconds, f.EvaluationSeconds, &r.EvaluationWindow, windowed},
		{"metricsDelaySeconds", p.MetricsDelaySeconds, f.MetricsDelaySeconds, &r.MetricsDelay, windowed},
		{"pingIntervalSeconds", general.PingIntervalSeconds, nil, &r.PingInterval, true},
		{"pingSpacingSeconds", p.PingSpacingSeconds, nil, &r.PingSpacing, st == config.StrategyDirect},
		{"pollSeconds", p.PollSeconds, nil, &r.PollInterval, st != config.StrategyDirect},
		{"trafficLookbackSeconds", p.TrafficLookbackSeconds, f.TrafficLookbackSeconds, &r.TrafficLookback, st != config.StrategyDirect},
	}
	stepFromSetting := false
	for _, s := range settings {
		v, src := s.pkl, "service.pkl rollout."+s.name
		if s.flg != nil {
			v, src = s.flg, "--rollout-"+flagName(s.name)
		}
		if v == nil {
			continue
		}
		if *v < 0 {
			return Rollout{}, invalid("%s cannot be negative, got %d", src, *v)
		}
		if !s.applies {
			return Rollout{}, invalid("%s does not apply to the %s strategy", src, st)
		}
		*s.dst = secs(*v)
		if s.name == "stepSeconds" {
			stepFromSetting = true
		}
	}
	// A canary holds ONE shared window: unless it is set, the hold is the delay plus the window.
	if st == config.StrategyCanary && !stepFromSetting {
		r.Step = r.MetricsDelay + r.EvaluationWindow
	}

	steps, src := p.Steps, "service.pkl rollout.steps"
	if f.Steps != nil {
		steps, src = f.Steps, "--rollout-steps"
	}
	if steps != nil {
		if st == config.StrategyDirect {
			return Rollout{}, invalid("%s does not apply to the direct strategy", src)
		}
		if n := len(steps); n > 0 && steps[n-1] == 100 { // a trailing 100% is implicit
			steps = steps[:n-1]
		}
		prev := 0
		for _, s := range steps {
			if s < 1 || s > 99 || s <= prev {
				return Rollout{}, invalid("%s must be strictly increasing percentages below 100, got %v", src, steps)
			}
			prev = s
		}
		if len(steps) == 0 {
			return Rollout{}, invalid("%s needs at least one step below 100", src)
		}
		r.Steps = append([]int(nil), steps...)
	}

	if v, src := firstInt(general.Concurrency, f.Concurrency, "service.pkl rollout.concurrency", "--concurrency"); v != nil {
		if *v < 1 || *v > config.MaxConcurrency {
			return Rollout{}, invalid("%s must be between 1 and %d, got %d", src, config.MaxConcurrency, *v)
		}
		r.Concurrency = *v
	}
	if v := firstFloat(general.ErrorThreshold, f.ErrorThreshold); v != nil {
		r.ErrorThreshold = *v
	}
	if v := firstFloat(general.MinInvocations, f.MinInvocations); v != nil {
		r.MinInvocations = *v
	}
	if math.IsNaN(r.ErrorThreshold) || r.ErrorThreshold < 0 || r.ErrorThreshold > 1 {
		return Rollout{}, invalid("the error threshold must be between 0 and 1")
	}
	if math.IsNaN(r.MinInvocations) || math.IsInf(r.MinInvocations, 0) || r.MinInvocations < 0 {
		return Rollout{}, invalid("the minimum invocations must be finite and non-negative")
	}
	if err := r.validate(); err != nil {
		return Rollout{}, err
	}
	return r, nil
}

func (r Rollout) validate() error {
	if r.PingInterval < time.Second || r.PingSpacing < time.Second {
		return invalid("ping interval and ping spacing must be at least 1 s")
	}
	if r.Strategy != config.StrategyDirect && r.TrafficLookback < MinTrafficLookback {
		return invalid("the traffic lookback must be at least %s, got %s", MinTrafficLookback, r.TrafficLookback)
	}
	if r.PollInterval < time.Second {
		return invalid("the poll interval must be at least 1 s")
	}
	if r.Strategy == config.StrategyCanary && len(r.Steps) != 1 {
		return invalid("canary takes exactly one step, got %v: use gradual for several", r.Steps)
	}
	windowed := r.Strategy != config.StrategyDirect || r.Watch > 0
	if windowed {
		floor, what := time.Second, "1 s"
		if r.Strict {
			floor, what = StrictMinWindow, "60 s"
		}
		if r.EvaluationWindow < floor {
			return invalid("the evaluation window must be at least %s on stage %q, got %s", what, r.Stage, r.EvaluationWindow)
		}
		if r.MetricsDelay < 0 || (r.Strict && r.MetricsDelay < floor) {
			return invalid("the metrics delay must be at least %s on stage %q, got %s", map[bool]string{true: "60 s", false: "0 s"}[r.Strict], r.Stage, r.MetricsDelay)
		}
	}
	need := r.MetricsDelay + r.EvaluationWindow
	switch r.Strategy {
	case config.StrategyCanary:
		// ONE shared window judged at the end of the hold: the hold must cover the delay and the window.
		if r.Step < need {
			return invalid("the hold of a step (%s) must cover the metrics delay plus the evaluation window (%s)", r.Step, need)
		}
	case config.StrategyGradual:
		// The stages are judged cumulatively from polled reads, not from a window of their own: a hold only has to be long
		// enough for one poll (the delay and the window belong to the bake).
		if r.Step < r.PollInterval {
			return invalid("the hold of a step (%s) must be at least one poll interval (%s)", r.Step, r.PollInterval)
		}
		if r.Strict && r.Step < MinStrictStageHold {
			return invalid("the hold of a stage on stage %q must be at least %s, got %s", r.Stage, MinStrictStageHold, r.Step)
		}
	}
	if r.Bake != 0 && r.Bake < need {
		return invalid("the bake (%s) must be zero or cover the metrics delay plus the evaluation window (%s)", r.Bake, need)
	}
	if !r.Strict {
		for name, d := range map[string]time.Duration{
			"step": r.Step, "bake": r.Bake, "watch": r.Watch, "evaluation window": r.EvaluationWindow,
			"metrics delay": r.MetricsDelay, "ping interval": r.PingInterval, "ping spacing": r.PingSpacing, "poll interval": r.PollInterval,
		} {
			if d > RelaxedMaxWait {
				return invalid("on stage %q no wait may exceed %s: the %s is %s", r.Stage, RelaxedMaxWait, name, d)
			}
		}
		if total := time.Duration(len(r.Steps))*r.Step + r.Bake + r.Watch; total > RelaxedMaxTotal {
			return invalid("on stage %q the checks may take %s in total at most, this rollout takes %s", r.Stage, RelaxedMaxTotal, total)
		}
	}
	return nil
}

// Policy is the blue/green policy the alias controller and the executor read. The final 100% is
// the last step. A direct rollout gets a nonzero interval so the policy stays well formed.
func (r Rollout) Policy() deployer.RolloutConfig {
	step := r.Step
	if step <= 0 {
		step = r.MetricsDelay + r.EvaluationWindow
	}
	bake := r.Bake
	if r.Strategy == config.StrategyDirect {
		bake = r.Watch
	}
	lookback := r.TrafficLookback
	if r.Strategy == config.StrategyDirect {
		lookback = 0
	}
	return deployer.RolloutConfig{
		Steps: append(append([]int(nil), r.Steps...), 100), Interval: step, Bake: bake,
		EvaluationWindow: r.EvaluationWindow, MetricsDelay: r.MetricsDelay,
		ErrorRateThreshold: r.ErrorThreshold, MinInvocations: r.MinInvocations,
		TrafficLookback: lookback, Strict: r.Strict,
	}
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

func firstInt(pkl, flag *int, pklName, flagName string) (*int, string) {
	if flag != nil {
		return flag, flagName
	}
	return pkl, pklName
}

func firstFloat(pkl, flag *float64) *float64 {
	if flag != nil {
		return flag
	}
	return pkl
}

// flagName maps a setting name to its flag suffix (stepSeconds -> step-seconds).
func flagName(setting string) string {
	out := make([]byte, 0, len(setting)+2)
	for i := 0; i < len(setting); i++ {
		c := setting[i]
		if c >= 'A' && c <= 'Z' {
			out = append(out, '-', c+'a'-'A')
		} else {
			out = append(out, c)
		}
	}
	return string(out)
}
