package run

import (
	"context"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// retryWrite is the ONE wrapper of the conditional DynamoDB writes that are not a ledger step: the reservation,
// the FUNCTION rows, the OP status and phase, the alias baselines, the close of the operation, the onboarding and
// the unblock of a resume (the ledger steps are retried by the engine with the same policy and the same rule).
//
// A write that fails with a transient error (throttling, a transaction conflict, a timeout, a 5xx, a lost
// response: engine.RetryableWrite) is sent again with the exponential backoff of engine.Policy (the default
// policy: 6 attempts in all), then the error wraps engine.ErrWriteRetriesExhausted.
//
// Resending is safe because the store judges the resend by its own-write criterion (store.Transact, replayOfOurs):
// when the first send had landed and only its answer was lost, the condition of the resend fails on the row our
// write left and the store reports success (WriteInfo.OwnReplay), not a conflict. A condition that fails and is NOT
// our own write comes back as ErrConditionFailed / ErrTransactionCanceled, which are never retried, and a lost
// lease (the fence of STATE joins the transaction) is final too. The returned WriteInfo is the one of the last
// attempt, with OwnReplay set when ANY attempt was recognized as ours (a later attempt can fail for another reason
// only after the first one applied).
func retryWrite(ctx context.Context, clk engine.Clock, do func() (store.WriteInfo, error)) (store.WriteInfo, error) {
	var last store.WriteInfo
	err := engine.Policy{}.RunWrite(ctx, clk, func() error {
		info, err := do()
		if info.OwnReplay {
			last.OwnReplay = true
		}
		last.Items = info.Items
		return err
	}, func(failed int, wait time.Duration, err error) {
		telemetry.Event(ctx, telemetry.EventRetry, telemetry.Attempt(int64(failed)), telemetry.BackoffMS(wait.Milliseconds()), telemetry.ErrorClassOf(err))
	})
	return last, err
}
