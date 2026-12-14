package deploy

import (
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// resolveRollout is the recoverable mode's rollout: the flags, then the `rollout` block of
// service.pkl, then the defaults of the stage (package strategy), validated for the stage. An
// unknown --rollout is an error here, not the silent gradual of the classic path.
func resolveRollout(opts Options, svc *config.ServiceConfig) (strategy.Rollout, error) {
	f, err := rolloutFlags(opts)
	if err != nil {
		return strategy.Rollout{}, err
	}
	return strategy.Resolve(svc.Stage, svc.Rollout, f)
}

// rolloutFlags turns the Options into the flags the resolver reads: only the ones the user gave.
func rolloutFlags(opts Options) (strategy.Flags, error) {
	f := strategy.Flags{Strategy: opts.Rollout, SafeDeploy: opts.SafeDeploy}
	if opts.RolloutSteps != "" {
		steps, err := parseRolloutSteps(opts.RolloutSteps)
		if err != nil {
			return f, fmt.Errorf("%w: %w", strategy.ErrInvalid, err)
		}
		f.Steps = steps
	}
	given := func(set bool, v int) *int {
		if set || v != 0 {
			return &v
		}
		return nil
	}
	f.StepSeconds = given(opts.StepSecondsSet, opts.StepSeconds)
	f.BakeSeconds = given(opts.BakeSecondsSet, opts.BakeSeconds)
	f.EvaluationSeconds = given(opts.EvaluationSecondsSet, opts.EvaluationSeconds)
	f.MetricsDelaySeconds = given(opts.MetricsDelaySecondsSet, opts.MetricsDelaySeconds)
	f.TrafficLookbackSeconds = given(opts.TrafficLookbackSecondsSet, opts.TrafficLookbackSeconds)
	f.WatchSeconds = given(opts.WatchSecondsSet, opts.WatchSeconds)
	f.Concurrency = given(opts.ConcurrencySet, opts.Concurrency)
	if opts.ErrorThresholdSet || opts.ErrorThreshold != 0 {
		v := opts.ErrorThreshold
		f.ErrorThreshold = &v
	}
	if opts.MinInvocationsSet || opts.MinInvocations != 0 {
		v := opts.MinInvocations
		f.MinInvocations = &v
	}
	return f, nil
}
