package strategy

import (
	"fmt"
	"slices"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Judge is how the health of the new version of ONE function is decided.
type Judge string

const (
	// JudgeMetrics: the error rate of the shared CloudWatch window, plus the pings.
	JudgeMetrics Judge = "metrics"
	// JudgeHealthcheck: low traffic, only the healthcheck pings (any error fails).
	JudgeHealthcheck Judge = "healthcheck"
)

// Stage is one intermediate step of a rollout: every function moves to Percent, then ONE hold
// for the whole service (not one per function).
type Stage struct {
	Percent int
	// Hold is how long the stage dwells. The hold polls CloudWatch every Plan.PollInterval and judges the new version
	// cumulatively; a bad read ends it at once.
	Hold time.Duration
	// Window is true when a CloudWatch window is read at the end of the hold (one GetMetricData
	// for the service); false when only pings judge it.
	Window bool
	// UntilData ends the hold as soon as every function judged by metrics has shown a datapoint of the new version (the data
	// grace of a strict plan); without it the hold dwells its whole length.
	UntilData bool
}

// Plan is what the executor does for a service: a pure function of the Rollout and the traffic
// classes, so a resume that reads the same persisted classes reaches the same plan.
type Plan struct {
	// Requested is the strategy of the configuration; Strategy the one that runs. They differ
	// only when a gradual rollout degrades to direct (Degraded, with Reason).
	Requested, Strategy config.Strategy
	Degraded            bool
	Reason              string
	// Stages are the intermediate steps in order; the final 100% always follows. None for direct.
	Stages []Stage
	// Bake observes after 100% (gradual); Watch does the same for direct. Both zero when off.
	Bake, Watch time.Duration
	// MetricsWindow is true when any window reads CloudWatch (a stage, the bake or the watch).
	MetricsWindow             bool
	EvaluationWindow          time.Duration
	MetricsDelay              time.Duration
	PingInterval, PingSpacing time.Duration
	// PollInterval and MinInvocations drive the polled judgment of a stage hold. Strict is the stage rule for the cap:
	// when it expires and a function with traffic has fewer than MinInvocations invocations (or none), a strict stage
	// (prod, any stage but dev/feature) fails closed and reverts; dev/feature judge it by the healthcheck pings only.
	PollInterval   time.Duration
	MinInvocations float64
	Strict         bool
	FinalPings     int
	ErrorThreshold float64
	Concurrency    int
	// Judge says how each function is judged (every function of Input.Traffic).
	Judge map[string]Judge
	// LowTraffic lists, sorted, the functions judged by the healthcheck only.
	LowTraffic []string
}

// Input is what the resolver needs: the effective Rollout (Config) and the persisted traffic class of
// every function of the service. A function whose class is empty (new alias, not measured) is
// treated as low traffic: nothing to compare with, so only the healthcheck judges it.
type Input struct {
	Config  Rollout
	Traffic map[string]model.TrafficClass
}

// Resolver turns an Input into a Plan. The executor consumes this interface.
type Resolver interface {
	Resolve(Input) (Plan, error)
}

// Default is the Resolver of the product.
type Default struct{}

// Resolve implements Resolver.
func (Default) Resolve(in Input) (Plan, error) { return Build(in.Config, in.Traffic) }

// Build computes the Plan. Rules:
//   - direct: no stages; spaced final pings; optional Watch, only when some function has traffic or was not measured
//     (a metrics window only if some function has traffic).
//   - gradual: if EVERY function is low traffic (or there are none) the plan is direct, with
//     no window (Degraded), except in a strict stage (Rollout.Strict, prod), which never degrades: it runs the full
//     stages, every function judged by the healthcheck and any error of the new version (each stage reads CloudWatch; only the rate
//     comparison with the old version does not apply), and no bake. Otherwise the stages hold once per step for the whole service, with a
//     window, and low functions ride along judged by the healthcheck.
func Build(cfg Rollout, traffic map[string]model.TrafficClass) (Plan, error) {
	if cfg.Strategy == "" {
		return Plan{}, fmt.Errorf("%w: no strategy", ErrInvalid)
	}
	p := Plan{
		Requested: cfg.Strategy, Strategy: cfg.Strategy,
		EvaluationWindow: cfg.EvaluationWindow, MetricsDelay: cfg.MetricsDelay,
		PingInterval: cfg.PingInterval, PingSpacing: cfg.PingSpacing, FinalPings: FinalPings,
		ErrorThreshold: cfg.ErrorThreshold, Concurrency: cfg.Concurrency,
		PollInterval: cfg.PollInterval, MinInvocations: cfg.MinInvocations, Strict: cfg.Strict,
		Judge: make(map[string]Judge, len(traffic)),
	}
	withTraffic, unmeasured := 0, 0
	for fn, class := range traffic {
		if class == model.TrafficWithTraffic {
			p.Judge[fn] = JudgeMetrics
			withTraffic++
			continue
		}
		if class == "" {
			unmeasured++
		}
		p.Judge[fn] = JudgeHealthcheck
		p.LowTraffic = append(p.LowTraffic, fn)
	}
	slices.Sort(p.LowTraffic)

	// A strict stage (prod) never degrades to direct: with no traffic the full plan runs, judged by the healthcheck only.
	if cfg.Strategy != config.StrategyDirect && withTraffic == 0 && !cfg.Strict {
		p.Strategy, p.Degraded = config.StrategyDirect, true
		if len(traffic) == 0 {
			p.Reason = "no function to measure: direct"
		} else {
			p.Reason = "every function is low traffic: judged by the healthcheck only, direct"
		}
		return p, nil
	}
	switch cfg.Strategy {
	case config.StrategyDirect:
		// The watch observes traffic: it is skipped when every function was measured and has none (the final pings
		// already judged the new version). A function that was not measured (new alias, unreadable metrics) keeps it.
		if withTraffic > 0 || unmeasured > 0 || cfg.Safe {
			p.Watch = cfg.Watch
		}
		p.MetricsWindow = p.Watch > 0 && withTraffic > 0
		if cfg.Safe && p.Watch > 0 && len(traffic) > 0 {
			// A safe deploy exists to catch the errors of the tests a developer runs during the watch, on functions that
			// have no traffic of their own: every function is judged by its CloudWatch errors, whatever its class.
			for fn := range p.Judge {
				p.Judge[fn] = JudgeMetrics
			}
			p.MetricsWindow = true
		}
	default:
		for _, pct := range cfg.Steps {
			p.Stages = append(p.Stages, Stage{Percent: pct, Hold: cfg.Step, Window: true})
		}
		// The stages always read CloudWatch (the same batched read every poll): a function judged by the healthcheck fails on any
		// error of the new version, with no rate comparison against the old one. The bake only runs when some function has traffic.
		if withTraffic > 0 {
			p.Bake = cfg.Bake
		}
		p.MetricsWindow = true
	}
	return p, nil
}
