package config

import (
	"errors"
	"fmt"
	"math"
)

// Strategy is how a service moves its aliases to the new versions (recoverable mode).
type Strategy string

const (
	// StrategyDirect: preflight, alias 100%, final pings a few seconds apart, no metrics window.
	StrategyDirect Strategy = "direct"
	// StrategyGradual: preflight, one or more intermediate steps (the default of the strict stages is 5, 20, 50, 75), each held for its hold and judged from one polled, cumulative read of the new version across the stages, 100%, optional bake.
	StrategyGradual Strategy = "gradual"
)

// Concurrency limits of rollout.concurrency / --concurrency (design section 4.1).
const (
	DefaultConcurrency = 10
	MaxConcurrency     = 25
)

// retiredCanary is the refusal of the retired canary strategy. A one-step gradual is what replaces it. The ledger does not
// record the strategy of an operation, so a deploy that began as canary is resumed with the strategy the resume resolves;
// when that is still canary (a flag or the service.pkl of the release checkout) it is refused with this message.
const retiredCanary = `the canary strategy was retired: use gradual (a one-step gradual replaces it: --rollout gradual --rollout-steps 10); ` +
	`to abandon a deploy that began as canary, run rollback`

// ParseStrategy accepts exactly "direct" or "gradual": anything else (a typo, another case, the retired
// "canary") is an error, never a silent default.
func ParseStrategy(s string) (Strategy, error) {
	switch st := Strategy(s); st {
	case StrategyDirect, StrategyGradual:
		return st, nil
	case "canary":
		return "", errors.New(retiredCanary)
	}
	return "", fmt.Errorf("unknown rollout strategy %q: use direct or gradual", s)
}

// RolloutSettings are the deploy-wide settings of a service that the recoverable mode reads
// (the `rollout` block of service.pkl). Every field is optional: absent means "the default of the
// stage". Pointers tell an absent value from an explicit zero. The flags of `deploy` take
// precedence over these, and these over the defaults (package strategy resolves them).
type RolloutSettings struct {
	// ParallelDeploys is how many deploys of the release (the CI matrix size) share the
	// Lambda API quota of the account at once; it sets the rate each process starts at.
	// 0 (absent) means 1, the right value for a deploy of one service. The flag
	// --parallel-deploys and DRAFT_DEPLOY_PARALLEL_DEPLOYS take precedence.
	ParallelDeploys int `json:"parallelDeploys,omitempty"`
	// Concurrency is how many functions of the service are built and released at once
	// (default 10, 1..25).
	Concurrency *int `json:"concurrency,omitempty"`
	// Strategy is "direct" or "gradual". Absent: direct in dev and feature, gradual (the progressive plan) in the strict stages.
	Strategy string `json:"strategy,omitempty"`
	// Steps are the intermediate percentages (gradual: one or more).
	Steps []int `json:"steps,omitempty"`
	// StepSeconds is the hold of each intermediate step (gradual: the dwell of every stage).
	StepSeconds *int `json:"stepSeconds,omitempty"`
	// BakeSeconds is the observation after 100% (gradual; direct uses 0).
	BakeSeconds *int `json:"bakeSeconds,omitempty"`
	// WatchSeconds is the observation after 100% of `direct` ("direct + watch"). Absent: none (a safe deploy of dev or feature sets 60).
	WatchSeconds *int `json:"watchSeconds,omitempty"`
	// EvaluationSeconds is the CloudWatch evaluation window; MetricsDelaySeconds the delay CloudWatch needs.
	EvaluationSeconds   *int `json:"evaluationSeconds,omitempty"`
	MetricsDelaySeconds *int `json:"metricsDelaySeconds,omitempty"`
	// PingIntervalSeconds spaces the pings of a hold or a watch (20 in dev and feature, 30 elsewhere); PingSpacingSeconds spaces the
	// final pings of a direct release (7 in dev and feature, 3 elsewhere).
	PingIntervalSeconds *int `json:"pingIntervalSeconds,omitempty"`
	PingSpacingSeconds  *int `json:"pingSpacingSeconds,omitempty"`
	// PollSeconds is how often a gradual hold reads CloudWatch (one batched read for the service) to decide
	// as soon as every function with traffic has minInvocations; the hold is the cap. Default 15.
	PollSeconds *int `json:"pollSeconds,omitempty"`
	// TrafficLookbackSeconds is the lookback (default 300, minimum 180) over which the traffic of the blue version is
	// classified in gradual. It is a CloudWatch read, not a wait.
	TrafficLookbackSeconds *int `json:"trafficLookbackSeconds,omitempty"`
	// ErrorThreshold is the maximum error rate of the new version (0..1); MinInvocations the
	// invocation count below which a function counts as low traffic.
	ErrorThreshold *float64 `json:"errorThreshold,omitempty"`
	MinInvocations *float64 `json:"minInvocations,omitempty"`
}

// DeclaredField names the first recoverable-only rollout field the service sets, or "" if none
// (parallelDeploys has its own refusal). Used by the F15 refusal in the classic deploy.
func (r *RolloutSettings) DeclaredField() string {
	if r == nil {
		return ""
	}
	switch {
	case r.Concurrency != nil:
		return "concurrency"
	case r.Strategy != "":
		return "strategy"
	case len(r.Steps) > 0:
		return "steps"
	case r.StepSeconds != nil:
		return "stepSeconds"
	case r.BakeSeconds != nil:
		return "bakeSeconds"
	case r.WatchSeconds != nil:
		return "watchSeconds"
	case r.EvaluationSeconds != nil:
		return "evaluationSeconds"
	case r.MetricsDelaySeconds != nil:
		return "metricsDelaySeconds"
	case r.PingIntervalSeconds != nil:
		return "pingIntervalSeconds"
	case r.PingSpacingSeconds != nil:
		return "pingSpacingSeconds"
	case r.PollSeconds != nil:
		return "pollSeconds"
	case r.TrafficLookbackSeconds != nil:
		return "trafficLookbackSeconds"
	case r.ErrorThreshold != nil:
		return "errorThreshold"
	case r.MinInvocations != nil:
		return "minInvocations"
	}
	return ""
}

// Validate checks what does not depend on the stage: names, signs and ranges. The minimums per
// stage are checked when the settings are resolved (package strategy). A nil receiver is valid.
func (r *RolloutSettings) Validate() error {
	if r == nil {
		return nil
	}
	if r.ParallelDeploys < 0 {
		return fmt.Errorf("rollout.parallelDeploys must be a positive integer (or absent), got %d", r.ParallelDeploys)
	}
	if r.Concurrency != nil && (*r.Concurrency < 1 || *r.Concurrency > MaxConcurrency) {
		return fmt.Errorf("rollout.concurrency must be between 1 and %d, got %d", MaxConcurrency, *r.Concurrency)
	}
	if r.Strategy != "" {
		if _, err := ParseStrategy(r.Strategy); err != nil {
			return fmt.Errorf("rollout.strategy: %w", err)
		}
	}
	prev := 0
	for _, p := range r.Steps {
		if p < 1 || p > 100 || p <= prev {
			return fmt.Errorf("rollout.steps must be strictly increasing percentages from 1 to 100, got %v", r.Steps)
		}
		prev = p
	}
	for name, v := range map[string]*int{
		"stepSeconds": r.StepSeconds, "bakeSeconds": r.BakeSeconds, "watchSeconds": r.WatchSeconds,
		"evaluationSeconds": r.EvaluationSeconds, "metricsDelaySeconds": r.MetricsDelaySeconds,
		"pingIntervalSeconds": r.PingIntervalSeconds, "pingSpacingSeconds": r.PingSpacingSeconds, "pollSeconds": r.PollSeconds, "trafficLookbackSeconds": r.TrafficLookbackSeconds,
	} {
		if v != nil && *v < 0 {
			return fmt.Errorf("rollout.%s cannot be negative, got %d", name, *v)
		}
	}
	if r.ErrorThreshold != nil && (math.IsNaN(*r.ErrorThreshold) || *r.ErrorThreshold < 0 || *r.ErrorThreshold > 1) {
		return fmt.Errorf("rollout.errorThreshold must be between 0 and 1")
	}
	if r.MinInvocations != nil && (math.IsNaN(*r.MinInvocations) || math.IsInf(*r.MinInvocations, 0) || *r.MinInvocations < 0) {
		return fmt.Errorf("rollout.minInvocations must be finite and non-negative")
	}
	return nil
}
