package run

import (
	"context"
	"sync"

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
// (a failed preflight) and the operation was blocked. Only the FIRST step of each lane (Spec.Function) is flagged
// (contract-15: the gate is per lane, so the FAILED row blocks its own lane even when another lane's step ran
// first): every later step of a lane starts behind the CONFIRMED row of that one, and nothing else may skip a
// FAILED row. INTENT and UNKNOWN are never
// skipped (the engine ignores the flag for them), so a pending step still blocks.
//
// The alias controller (X6) takes the concrete engine and has no retry flag: its validations use engine.AllowAfterFailed
// (resumeStep), see the doc of Resume.
type retryRunner struct {
	eng   *engine.Engine
	mu    sync.Mutex
	spent map[string]bool // lanes whose first step already took the flag
}

// take reports whether the retry flag is still to be used, and uses it. It is nil-safe: a Kit without a retry
// has nothing to take.
func (r *retryRunner) take() bool { return r.takeLane("") }

// takeLane is take for the lane of function fn ("" is the global lane).
func (r *retryRunner) takeLane(fn string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.spent[fn] {
		return false
	}
	if r.spent == nil {
		r.spent = map[string]bool{}
	}
	r.spent[fn] = true
	return true
}

func (r *retryRunner) Run(ctx context.Context, spec engine.Spec) (engine.Result, error) {
	if r.takeLane(spec.Function) {
		spec.AfterFailed = true
	}
	return r.eng.Run(ctx, spec)
}

func (r *retryRunner) Next() int64 { return r.eng.Next() }

// Reserve is the engine's (see engine.Engine.Reserve).
func (r *retryRunner) Reserve(ctx context.Context) (context.Context, int64, func()) {
	return r.eng.Reserve(ctx)
}
