package alias

import (
	"context"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Rollout runs the whole sequence of the package documentation for a version
// that is already published, and rolls the alias back by itself when a step
// FAILED after the alias moved. A step left INTENT or UNKNOWN (the process was
// cut, the lease was lost) is NOT rolled back here: the engine refuses to go on
// and resume resolves it against AWS.
//
// The error is the cause of the failure (joined with the rollback's own error if
// the rollback failed too); Outcome says whether the alias was restored.
func (c *Controller) Rollout(ctx context.Context, p Params, b Baseline) (out Outcome, err error) {
	cfg := c.cfg.Rollout
	out = Outcome{Version: p.Version, BlueVersion: b.BlueVersion, Strategy: string(deployer.RolloutStrategyGradual)}
	if b.Traffic == telemetry.TrafficLow && !p.Health.Enabled {
		return out, ErrHealthcheckRequired
	}
	if p.Health.Enabled {
		if err = c.Preflight(ctx, p, b); err != nil {
			return out, err // the alias never moved
		}
	}
	forward := func(percent int, from string) Move {
		m := Move{Function: p.Function, Alias: p.Alias, Version: p.Version, GreenPercent: percent, From: from, NoHealthcheck: !p.Health.Enabled}
		if percent < 100 {
			m.Blue = from
		}
		return m
	}

	if b.BlueVersion == "" { // a new alias: nothing to roll back to
		out.Strategy = string(deployer.RolloutStrategyDirect)
		if _, err = c.MoveAlias(ctx, forward(100, "")); err != nil {
			return out, err
		}
		if err = c.ValidateService(ctx, p, b); err != nil {
			return out, err
		}
		out.FinalPercent = 100
		return out, nil
	}

	attempted := false
	fail := func(cause error) (Outcome, error) { return c.rollback(ctx, p, b, out, attempted, cause) }
	move := func(percent int) error {
		attempted = true
		_, merr := c.MoveAlias(ctx, forward(percent, b.BlueVersion))
		return merr
	}

	if p.Strategy == deployer.RolloutStrategyDirect {
		out.Strategy = string(deployer.RolloutStrategyDirect)
		if err = move(100); err != nil {
			return fail(err)
		}
		if err = c.ValidateService(ctx, p, b); err != nil {
			return fail(err)
		}
		out.FinalPercent = 100
		return out, nil
	}
	for _, percent := range cfg.Steps {
		if percent == 100 {
			break
		}
		if err = move(percent); err != nil {
			return fail(err)
		}
		if err = c.ValidateStage(ctx, p, b, cfg.Interval); err != nil {
			return fail(err)
		}
		out.FinalPercent = percent
	}
	if err = move(100); err != nil {
		return fail(err)
	}
	if err = c.ValidateStage(ctx, p, b, cfg.Bake); err != nil {
		return fail(err)
	}
	// The last step of every deploy: X5 only deletes after a VALIDATE_SERVICE
	// CONFIRMED.
	if err = c.ValidateService(ctx, p, b); err != nil {
		return fail(err)
	}
	out.FinalPercent = 100
	return out, nil
}

// rollback restores the blue version with the only step allowed after a FAILED
// one, and validates the service.
func (c *Controller) rollback(ctx context.Context, p Params, b Baseline, out Outcome, attempted bool, cause error) (Outcome, error) {
	out.FinalPercent = 0
	last, ok := c.cfg.Engine.Last()
	if !attempted || !ok || last.Status != model.StepFailed {
		return out, cause // nothing moved, or the step is not closed: resume decides
	}
	out.RollbackReason = cause.Error()
	_, err := c.RollbackAlias(ctx, p, b)
	if err != nil {
		return out, errors.Join(cause, fmt.Errorf("rollback: %w", err))
	}
	out.RolledBack = true
	if err := c.ValidateService(ctx, p, b); err != nil {
		return out, errors.Join(cause, fmt.Errorf("rollback: %w", err))
	}
	return out, cause
}
