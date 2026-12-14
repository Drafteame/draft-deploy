// Package strategy decides HOW a service rolls out in the recoverable mode: which strategy
// (direct, gradual), with which waits, and, from the traffic class of its functions,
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
	"strings"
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
	RelaxedMaxTotal = 240 * time.Second
	// StrictMinWindow is the shortest evaluation window and metrics delay of a strict stage.
	StrictMinWindow = 60 * time.Second
)

// DefaultPoll is how often a stage hold reads CloudWatch (pollSeconds).
const DefaultPoll = 15 * time.Second

// Lookback of the traffic classification of the blue version (gradual): a CloudWatch read, never a wait, so
// it does not count toward the limits of the waits of dev and feature.
const (
	DefaultTrafficLookback = 300 * time.Second
	MinTrafficLookback     = 180 * time.Second
)

// EnvSafeDeploy is the environment variable behind --safe-deploy: "true" turns it on.
const EnvSafeDeploy = "DRAFT_DEPLOY_SAFE_DEPLOY"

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
	// SafeDeploy (--safe-deploy, DRAFT_DEPLOY_SAFE_DEPLOY) turns the watch of dev and feature back on for this one deploy.
	SafeDeploy bool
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
	// Safe is true when a safe deploy turned the watch on in a relaxed stage: the watch then runs whatever the traffic
	// class of the functions, and judges every function by its CloudWatch errors (see Build).
	Safe bool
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

// DefaultStrategy is direct (no watch, see DefaultRelaxedWatch) in dev and feature, and the progressive plan (gradual) elsewhere: prod rolls out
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
	// DefaultRelaxedWatch is the observation after 100% of a direct release in dev and feature: none. Dev and feature get
	// almost no traffic, so the only invocations CloudWatch could count are the pings, whose answer is already known.
	DefaultRelaxedWatch = time.Duration(0)
	// SafeDeployWatch is the observation a safe deploy turns on in dev and feature.
	SafeDeployWatch = 60 * time.Second
	// DefaultRelaxedPingSpacing spaces the final pings of a direct release in dev and feature: with FinalPings pings the
	// release ends about two spacings after the code is live, and a function with reserved concurrency 1 is never pinged
	// while its previous ping still runs.
	DefaultRelaxedPingSpacing = 7 * time.Second
	// DefaultRelaxedPingInterval spaces the healthchecks of a watch (and of the holds) in dev and feature.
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
		r.PingSpacing = DefaultRelaxedPingSpacing
		if st == config.StrategyDirect {
			r.Watch = DefaultRelaxedWatch
		}
	}
	if st != config.StrategyDirect {
		r.TrafficLookback = DefaultTrafficLookback
	}
	if st == config.StrategyGradual {
		if strict {
			// The progressive plan: every stage dwells DefaultProdStageHold, then the bake at 100% (StrictDefaultBake, see Resolve).
			r.Steps, r.Step = append([]int(nil), DefaultProdSteps...), DefaultProdStageHold
		} else {
			r.Steps, r.Step, r.MetricsDelay, r.EvaluationWindow = []int{10, 50}, secs(45), secs(20), secs(20)
		}
	}
	return r
}

// Resolve merges the defaults of the stage, the `rollout` block of service.pkl (may be nil) and
// the flags, and validates the result. A setting that does not apply to the strategy (steps with
// direct, a bake with direct) is an error when it comes from a flag or from a pkl whose strategy is
// the effective one; a pkl value meant for another strategy is ignored when a flag overrides it.
//
// Every independent mistake is reported at once: the error lists one Problem per mistake (see Problems), each naming the
// setting and how to fix it, and each matching ErrInvalid. Only an unparsable block, an unknown strategy and direct on a strict
// stage stop early, since the checks after them would be meaningless.
func Resolve(stage string, svc *config.RolloutSettings, f Flags) (Rollout, error) {
	var errs []error
	fail := func(format string, a ...any) {
		errs = append(errs, &Problem{Stage: stage, Message: fmt.Sprintf(format, a...)})
	}
	if err := svc.Validate(); err != nil {
		return Rollout{}, &Problem{Stage: stage, Message: "service.pkl " + err.Error()}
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
			return Rollout{}, &Problem{Stage: stage, Message: "--rollout: " + err.Error()}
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
		return Rollout{}, &Problem{Stage: stage, Message: fmt.Sprintf("%s direct is not allowed on stage %q: it rolls out progressively; set it to gradual or remove it", origin, stage)}
	}
	r := defaults(st, IsStrict(stage))
	r.Stage = stage
	safe := f.SafeDeploy && !r.Strict && st == config.StrategyDirect

	ignorePkl := svc != nil && pklStrategy != "" && config.Strategy(pklStrategy) != st
	// One setting from the pkl and from the flag: the flag wins; the name tells the source in errors.
	type setting struct {
		name      string
		pkl, flg  *int
		dst       *time.Duration
		applies   bool
		appliesTo string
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
		{"stepSeconds", p.StepSeconds, f.StepSeconds, &r.Step, st != config.StrategyDirect, "gradual"},
		{"bakeSeconds", p.BakeSeconds, f.BakeSeconds, &r.Bake, st == config.StrategyGradual, "gradual"},
		{"watchSeconds", p.WatchSeconds, f.WatchSeconds, &r.Watch, st == config.StrategyDirect, "direct"},
		{"evaluationSeconds", p.EvaluationSeconds, f.EvaluationSeconds, &r.EvaluationWindow, windowed, "gradual, or direct with a watch"},
		{"metricsDelaySeconds", p.MetricsDelaySeconds, f.MetricsDelaySeconds, &r.MetricsDelay, windowed, "gradual, or direct with a watch"},
		{"pingIntervalSeconds", general.PingIntervalSeconds, nil, &r.PingInterval, true, ""},
		{"pingSpacingSeconds", p.PingSpacingSeconds, nil, &r.PingSpacing, st == config.StrategyDirect, "direct"},
		{"pollSeconds", p.PollSeconds, nil, &r.PollInterval, st != config.StrategyDirect, "gradual"},
		{"trafficLookbackSeconds", p.TrafficLookbackSeconds, f.TrafficLookbackSeconds, &r.TrafficLookback, st != config.StrategyDirect, "gradual"},
	}
	// src names where the effective value of a setting comes from, for the errors of validate.
	sources := map[string]string{}
	src := func(name string) string {
		if s, ok := sources[name]; ok {
			return s
		}
		return "service.pkl rollout." + name
	}
	for _, s := range settings {
		v, from := s.pkl, "service.pkl rollout."+s.name
		if s.flg != nil {
			v, from = s.flg, "--rollout-"+flagName(s.name)
		}
		if v == nil {
			continue
		}
		sources[s.name] = from
		if *v < 0 {
			fail("%s cannot be negative, got %d: set it to 0 or more", from, *v)
			continue
		}
		if !s.applies {
			fail("%s does not apply to the %s strategy: remove it (it only applies to %s)", from, st, s.appliesTo)
			continue
		}
		*s.dst = secs(*v)
	}

	// A safe deploy watches for SafeDeployWatch unless this deploy gave the watch explicitly (flag) or the service
	// already asks for one (service.pkl).
	if safe && f.WatchSeconds == nil && r.Watch == 0 {
		r.Watch = SafeDeployWatch
	}
	r.Safe = safe && r.Watch > 0

	if r.Strict && st == config.StrategyGradual && p.BakeSeconds == nil && f.BakeSeconds == nil {
		// A strict progressive plan observes the new version at 100% for StrictDefaultBake (never less than the delay plus the window,
		// which a bake must cover). It only runs when a function of the plan had traffic: a plan with none is direct (see Build).
		r.Bake = max(StrictDefaultBake, r.MetricsDelay+r.EvaluationWindow)
	}

	steps, from := p.Steps, "service.pkl rollout.steps"
	if f.Steps != nil {
		steps, from = f.Steps, "--rollout-steps"
	}
	if steps != nil {
		if n := len(steps); n > 0 && steps[n-1] == 100 { // a trailing 100% is implicit
			steps = steps[:n-1]
		}
		prev, ordered := 0, true
		for _, s := range steps {
			if s < 1 || s > 99 || s <= prev {
				ordered = false
			}
			prev = s
		}
		switch {
		case st == config.StrategyDirect:
			fail("%s does not apply to the direct strategy: remove it, or set the strategy to gradual", from)
		case !ordered:
			fail("%s must be strictly increasing percentages below 100, got %v: for example [10, 50] (the final 100 is implicit)", from, steps)
		case len(steps) == 0:
			fail("%s needs at least one step below 100: for example [10, 50] (the final 100 is implicit)", from)
		default:
			r.Steps = append([]int(nil), steps...)
		}
	}

	if v, from := firstInt(general.Concurrency, f.Concurrency, "service.pkl rollout.concurrency", "--concurrency"); v != nil {
		if *v < 1 || *v > config.MaxConcurrency {
			fail("%s must be between 1 and %d, got %d", from, config.MaxConcurrency, *v)
		} else {
			r.Concurrency = *v
		}
	}
	if v := firstFloat(general.ErrorThreshold, f.ErrorThreshold); v != nil {
		r.ErrorThreshold = *v
	}
	if v := firstFloat(general.MinInvocations, f.MinInvocations); v != nil {
		r.MinInvocations = *v
	}
	if math.IsNaN(r.ErrorThreshold) || r.ErrorThreshold < 0 || r.ErrorThreshold > 1 {
		fail("%s is %v: the error threshold must be between 0 and 1 (for example 0.0075)", flagOr(f.ErrorThreshold, "errorThreshold"), r.ErrorThreshold)
	}
	if math.IsNaN(r.MinInvocations) || math.IsInf(r.MinInvocations, 0) || r.MinInvocations < 0 {
		fail("%s is %v: the minimum invocations must be finite and non-negative (for example 50)", flagOr(f.MinInvocations, "minInvocations"), r.MinInvocations)
	}
	for _, msg := range r.validate(src) {
		fail("%s", msg)
	}
	if err := joinInvalid(errs); err != nil {
		return Rollout{}, err
	}
	return r, nil
}

// validate returns the refusals of the effective values, each naming the setting (src gives its origin) and how to fix it.
func (r Rollout) validate(src func(name string) string) []string {
	var out []string
	fail := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	if r.PingInterval < time.Second {
		fail("%s is %s: the ping interval must be at least 1 s, set it to 1 or more", src("pingIntervalSeconds"), r.PingInterval)
	}
	if r.PingSpacing < time.Second {
		fail("%s is %s: the ping spacing must be at least 1 s, set it to 1 or more", src("pingSpacingSeconds"), r.PingSpacing)
	}
	if r.Strategy != config.StrategyDirect && r.TrafficLookback < MinTrafficLookback {
		fail("the traffic lookback must be at least %s, got %s: set %s to at least %d", MinTrafficLookback, r.TrafficLookback, src("trafficLookbackSeconds"), int(MinTrafficLookback/time.Second))
	}
	if r.PollInterval < time.Second {
		fail("the poll interval must be at least 1 s, got %s: set %s to 1 or more", r.PollInterval, src("pollSeconds"))
	}
	windowed := r.Strategy != config.StrategyDirect || r.Watch > 0
	if windowed {
		floor := time.Second
		if r.Strict {
			floor = StrictMinWindow
		}
		if r.EvaluationWindow < floor {
			fail("the evaluation window must be at least %d s on this stage, got %s: set %s to at least %d", int(floor/time.Second), r.EvaluationWindow, src("evaluationSeconds"), int(floor/time.Second))
		}
		if r.MetricsDelay < 0 || (r.Strict && r.MetricsDelay < floor) {
			least := 0
			if r.Strict {
				least = int(floor / time.Second)
			}
			fail("the metrics delay must be at least %d s on this stage, got %s: set %s to at least %d", least, r.MetricsDelay, src("metricsDelaySeconds"), least)
		}
	}
	need := r.MetricsDelay + r.EvaluationWindow
	if r.Strategy == config.StrategyGradual {
		// The stages are judged cumulatively from polled reads, not from a window of their own: a hold only has to be long
		// enough for one poll (the delay and the window belong to the bake).
		if r.Step < r.PollInterval {
			fail("the hold of a step (%s) must be at least one poll interval (%s): raise %s to at least %d or lower %s",
				r.Step, r.PollInterval, src("stepSeconds"), int(r.PollInterval/time.Second), src("pollSeconds"))
		}
		if r.Strict && r.Step < MinStrictStageHold {
			fail("the hold of a stage must be at least %s on this stage, got %s: set %s to at least %d", MinStrictStageHold, r.Step, src("stepSeconds"), int(MinStrictStageHold/time.Second))
		}
	}
	if r.Bake != 0 && r.Bake < need {
		fail("the bake (%s) must be zero or cover the metrics delay plus the evaluation window (%s): set %s to 0 or at least %d (metricsDelaySeconds + evaluationSeconds)",
			r.Bake, need, src("bakeSeconds"), int(need/time.Second))
	}
	if !r.Strict {
		for _, w := range []struct {
			what, name string
			d          time.Duration
		}{
			{"step", "stepSeconds", r.Step}, {"bake", "bakeSeconds", r.Bake}, {"watch", "watchSeconds", r.Watch},
			{"evaluation window", "evaluationSeconds", r.EvaluationWindow}, {"metrics delay", "metricsDelaySeconds", r.MetricsDelay},
			{"ping interval", "pingIntervalSeconds", r.PingInterval}, {"ping spacing", "pingSpacingSeconds", r.PingSpacing},
			{"poll interval", "pollSeconds", r.PollInterval},
		} {
			if w.d > RelaxedMaxWait {
				fail("no wait may exceed %s on this stage: the %s is %s, set %s to at most %d", RelaxedMaxWait, w.what, w.d, src(w.name), int(RelaxedMaxWait/time.Second))
			}
		}
		if total := time.Duration(len(r.Steps))*r.Step + r.Bake + r.Watch; total > RelaxedMaxTotal {
			fail("the checks may take %s in total at most on this stage, this rollout takes %s (steps x stepSeconds + bakeSeconds + watchSeconds): use fewer steps or shorter waits",
				RelaxedMaxTotal, total)
		}
	}
	return out
}

// Problem is one refusal of a rollout configuration: the stage it was resolved for and a message that names the setting
// (service.pkl rollout.<field> or the flag) and how to fix it. It matches ErrInvalid.
type Problem struct{ Stage, Message string }

func (p *Problem) Error() string {
	return fmt.Sprintf("%s: stage %s: %s", ErrInvalid, p.Stage, p.Message)
}

// Is makes errors.Is(p, ErrInvalid) hold.
func (p *Problem) Is(target error) bool { return target == ErrInvalid }

// invalidErrors are several problems of one configuration. Like errors.Join it unwraps to each of them (errors.Is ErrInvalid
// holds), but it prints one header and one problem per line, so the deploy log and the outcome stay readable.
type invalidErrors []error

func (l invalidErrors) Error() string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "%s (%d problems):", ErrInvalid, len(l))
	for _, p := range Problems(l) {
		_, _ = fmt.Fprintf(&b, "\n  - stage %s: %s", p.Stage, p.Message)
	}
	return b.String()
}

// Unwrap returns every problem.
func (l invalidErrors) Unwrap() []error { return l }

func joinInvalid(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	return invalidErrors(errs)
}

// Problems lists the problems of an error of Resolve, in order. An error that is not a Problem becomes one with its text.
func Problems(err error) []Problem {
	if err == nil {
		return nil
	}
	var list invalidErrors
	if errors.As(err, &list) {
		var out []Problem
		for _, e := range list {
			out = append(out, Problems(e)...)
		}
		return out
	}
	var p *Problem
	if errors.As(err, &p) {
		return []Problem{*p}
	}
	return []Problem{{Message: strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")}}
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

func firstInt(pkl, flag *int, pklName, flagName string) (*int, string) {
	if flag != nil {
		return flag, flagName
	}
	return pkl, pklName
}

// flagOr names the origin of a float setting: its flag when given, else its service.pkl field.
func flagOr(flag *float64, name string) string {
	if flag != nil {
		return "--rollout-" + flagName(name)
	}
	return "service.pkl rollout." + name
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
