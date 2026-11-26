package recover

import (
	"context"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

type noSleep struct{}

func (noSleep) Now() time.Time                             { return time.Unix(0, 0) }
func (noSleep) Sleep(context.Context, time.Duration) error { return nil }

// A DynamoDB write that ran out of retries maps to the same block reason in rollback as in deploy and resume
// (run.blockReasonOf calls the same function): the close of a step after its Lambda call is AWS_RESULT_UNKNOWN, every
// other write AWS_ERROR, whatever the form of the failure.
func TestRollbackBlockReasonOfAWriteThatRanOutOfRetries(t *testing.T) {
	exhausted := engine.Policy{MaxAttempts: 1}.RunWrite(t.Context(), noSleep{}, func() error { return store.ErrResultUnknown }, nil)
	for name, tc := range map[string]struct {
		err  error
		want model.BlockReason
	}{
		"close of a step":    {&engine.WriteError{Seq: 2, Intent: false, Err: exhausted}, model.BlockAWSResultUnknown},
		"INTENT of a step":   {&engine.WriteError{Seq: 2, Intent: true, Err: exhausted}, model.BlockAWSError},
		"other write":        {exhausted, model.BlockAWSError},
		"lease lost, INTENT": {&engine.WriteError{Seq: 2, Intent: true, Err: store.ErrLeaseLost}, model.BlockLeaseLost},
	} {
		t.Run(name, func(t *testing.T) {
			if got := rollbackBlockReason(tc.err); got != tc.want {
				t.Fatalf("rollbackBlockReason = %s, want %s", got, tc.want)
			}
			if r, ok := BlockReasonOfWriteFailure(tc.err); ok && r != tc.want {
				t.Fatalf("BlockReasonOfWriteFailure = %s, want %s", r, tc.want)
			}
		})
	}
}
