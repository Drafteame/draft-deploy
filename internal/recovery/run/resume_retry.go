package run

import (
	"context"
	"sync/atomic"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
)

// stepRunner is what the step types (X3, X5, X7, X8) take as their engine.
type stepRunner interface {
	Run(ctx context.Context, spec engine.Spec) (engine.Result, error)
	Next() int64
}

// retryRunner is the engine of the steps of a resumed operation whose ledger ends at a FAILED step: the
// first step it runs is the explicit retry of that step (or of what replaces it), so it carries
// Spec.AfterFailed. Without it the gate of the engine would refuse every retry ("the previous step is not
// CONFIRMED: step N is FAILED"): a FAILED row is final and the retry is a new step.
//
// Two ways to reach that state, both a decision to try again: resolvePending closed the step a cut left open
// FAILED because AWS did not have the change (verify: not applied), or the earlier process ended a step FAILED
// (a failed preflight) and the operation was blocked. Only the FIRST step is flagged: every later step starts
// behind the CONFIRMED row of this one, and nothing else may skip a FAILED row. INTENT and UNKNOWN are never
// skipped (the engine ignores the flag for them), so a pending step still blocks.
//
// The alias controller (X6) takes the concrete engine and has no retry flag: its validations use engine.AllowAfterFailed
// (resumeStep), see the doc of Resume.
type retryRunner struct {
	eng   *engine.Engine
	spent atomic.Bool
}

// take reports whether the retry flag is still to be used, and uses it. It is nil-safe: a Kit without a retry
// has nothing to take.
func (r *retryRunner) take() bool { return r != nil && !r.spent.Swap(true) }

func (r *retryRunner) Run(ctx context.Context, spec engine.Spec) (engine.Result, error) {
	if r.take() {
		spec.AfterFailed = true
	}
	return r.eng.Run(ctx, spec)
}

func (r *retryRunner) Next() int64 { return r.eng.Next() }
