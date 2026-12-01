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

// rollback fills the Outcome of a failed Rollout from the shared rollback.
func (c *Controller) rollback(ctx context.Context, p Params, b Baseline, out Outcome, attempted bool, cause error) (Outcome, error) {
	out.FinalPercent = 0
	tried, rolledBack, err := c.rollbackAfterFailure(ctx, p, b, attempted, cause)
	if tried {
		out.RollbackReason = cause.Error()
	}
	out.RolledBack = rolledBack
	return out, err
}

// RollbackAfterFailure is the rollback of Rollout, public so that a caller that
// drives the steps one by one (G1-B) runs the very same logic: when a step FAILED
// after the alias was asked to move (attempted), restore the previous version with
// the only step allowed after a FAILED one (RollbackAlias) and validate the service.
// A step left INTENT or UNKNOWN is not rolled back (resume decides), nor is the
// case where nothing moved: it returns cause unchanged and rolledBack=false. If the
// rollback or its validation fails, the error is cause joined with that error.
// rolledBack is true once the alias was restored, even if the validation failed,
// and false if RollbackAlias itself failed.
func (c *Controller) RollbackAfterFailure(ctx context.Context, p Params, b Baseline, attempted bool, cause error) (rolledBack bool, err error) {
	_, rolledBack, err = c.rollbackAfterFailure(ctx, p, b, attempted, cause)
	return rolledBack, err
}

// rollbackAfterFailure also says whether a rollback was tried at all (tried), so
// Rollout can fill RollbackReason without comparing errors.
func (c *Controller) rollbackAfterFailure(ctx context.Context, p Params, b Baseline, attempted bool, cause error) (tried, rolledBack bool, err error) {
	last, ok := c.cfg.Engine.LastOf(p.Function) // the lane of the function: other functions may be running
	if !ok || last.Status != model.StepFailed {
		// One step at a time (the serial executor) the failing row is the last of the ledger, whatever its lane.
		last, ok = c.cfg.Engine.Last()
	}
	if !attempted || !ok || last.Status != model.StepFailed {
		return false, false, cause
	}
	rolledBack, err = c.restore(ctx, p, b, cause)
	return true, rolledBack, err
}

// RestoreAfterResolvedMove is the second half of RollbackAfterFailure for a caller
// that resolved a pending UPDATE_ALIAS itself (INTENT or UNKNOWN, closed CONFIRMED by a
// verify that saw the alias moved): the guard on the last step does not apply to it,
// the move is a closed, confirmed step. Same restore, validation and error join.
func (c *Controller) RestoreAfterResolvedMove(ctx context.Context, p Params, b Baseline, cause error) (rolledBack bool, err error) {
	return c.restore(ctx, p, b, cause)
}

// restore puts the previous version back and validates the service; it is the one
// implementation behind both entry points.
func (c *Controller) restore(ctx context.Context, p Params, b Baseline, cause error) (rolledBack bool, err error) {
	if _, err := c.RollbackAlias(ctx, p, b); err != nil {
		return false, errors.Join(cause, fmt.Errorf("rollback: %w", err))
	}
	if err := c.validateRestored(ctx, p, b); err != nil {
		return true, errors.Join(cause, fmt.Errorf("rollback: %w", err))
	}
	return true, cause
}
