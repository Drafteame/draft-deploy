package run

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// wrClock records the waits and never sleeps.
type wrClock struct{ waits []time.Duration }

func (*wrClock) Now() time.Time { return time.Unix(0, 0) }
func (c *wrClock) Sleep(_ context.Context, d time.Duration) error {
	c.waits = append(c.waits, d)
	return nil
}

func transient() error { return &cdbTimeoutError{op: "TransactWriteItems"} }

// A transient failure is sent again with a growing wait until it gets through.
func TestRetryWriteSendsATransientFailureAgainWithAGrowingWait(t *testing.T) {
	clk := &wrClock{}
	calls := 0
	info, err := retryWrite(t.Context(), clk, func() (store.WriteInfo, error) {
		calls++
		if calls < engine.DefaultMaxAttempts {
			return store.WriteInfo{Items: 2}, transient()
		}
		return store.WriteInfo{Items: 2}, nil
	})
	if err != nil || calls != engine.DefaultMaxAttempts || info.Items != 2 {
		t.Fatalf("err = %v after %d calls (info %+v), want success on the last attempt", err, calls, info)
	}
	if len(clk.waits) != engine.DefaultMaxAttempts-1 {
		t.Fatalf("waits = %v, want one before every resend", clk.waits)
	}
	for i, w := range clk.waits {
		if w <= 0 || (i > 0 && w < clk.waits[i-1]) {
			t.Fatalf("waits = %v: want them positive and growing", clk.waits)
		}
	}
}

// The attempts are bounded: after them the error wraps engine.ErrWriteRetriesExhausted and the last error.
func TestRetryWriteIsBounded(t *testing.T) {
	clk := &wrClock{}
	calls := 0
	_, err := retryWrite(t.Context(), clk, func() (store.WriteInfo, error) { calls++; return store.WriteInfo{}, transient() })
	if calls != engine.DefaultMaxAttempts || !errors.Is(err, engine.ErrWriteRetriesExhausted) {
		t.Fatalf("calls = %d, err = %v, want %d attempts and the retries exhausted", calls, err, engine.DefaultMaxAttempts)
	}
	var te *cdbTimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want the last error inside", err)
	}
}

// What is not transient is never sent again: a condition that failed and is not our own write (the store already
// ruled out the own-write criterion), a canceled transaction, a lost lease, an invalid input.
func TestRetryWriteNeverSendsAgainWhatIsNotTransient(t *testing.T) {
	for name, fail := range map[string]error{
		"condition failed":     &store.ConditionFailedError{Key: model.Key{PK: "p", SK: "s"}},
		"transaction canceled": &store.TransactionCanceledError{Cause: errors.New("canceled")},
		"lease lost":           store.ErrLeaseLost,
		"invalid input":        store.ErrInvalidInput,
		"context canceled":     context.Canceled,
	} {
		t.Run(name, func(t *testing.T) {
			clk := &wrClock{}
			calls := 0
			_, err := retryWrite(t.Context(), clk, func() (store.WriteInfo, error) { calls++; return store.WriteInfo{}, fail })
			if calls != 1 || len(clk.waits) != 0 || !errors.Is(err, fail) || errors.Is(err, engine.ErrWriteRetriesExhausted) {
				t.Fatalf("calls = %d, waits = %v, err = %v: a failure that is not transient must come back at once", calls, clk.waits, err)
			}
		})
	}
}

// A resend that the store recognizes as our own write comes back as a success with OwnReplay set; the flag is kept
// even when the attempt that reported it is not the last one the wrapper saw.
func TestRetryWriteKeepsTheOwnWriteOfTheResend(t *testing.T) {
	calls := 0
	info, err := retryWrite(t.Context(), &wrClock{}, func() (store.WriteInfo, error) {
		calls++
		if calls == 1 {
			return store.WriteInfo{Items: 1}, transient() // landed, answer lost
		}
		return store.WriteInfo{Items: 1, OwnReplay: true}, nil // the resend found our row
	})
	if err != nil || calls != 2 || !info.OwnReplay {
		t.Fatalf("err = %v after %d calls, info %+v: the resend of a landed write must be our own and succeed", err, calls, info)
	}
}

// The block reason of a DynamoDB write that kept failing: AWS_ERROR when no Lambda call is pending (the INTENT, the
// reservation, the FUNCTION rows, the baselines, the phase, the close of the operation), AWS_RESULT_UNKNOWN when it
// is the close of a step whose Lambda call was made, whatever the form of the failure.
func TestBlockReasonOfADynamoDBWriteThatRanOutOfRetries(t *testing.T) {
	exhausted := func(cause error) error {
		return engine.Policy{MaxAttempts: 1}.RunWrite(t.Context(), &wrClock{}, func() error { return cause }, nil)
	}
	for name, cause := range map[string]error{"timeout": transient(), "throttled": &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "TransactWriteItems",
		Err: &smithy.GenericAPIError{Code: "ProvisionedThroughputExceededException", Message: "throughput exceeded", Fault: smithy.FaultClient}}} {
		t.Run(name, func(t *testing.T) {
			for what, tc := range map[string]struct {
				err  error
				want model.BlockReason
			}{
				"a write that is not a step":       {exhausted(cause), model.BlockAWSError},
				"the INTENT of a step":             {&engine.WriteError{Seq: 4, Intent: true, Err: exhausted(cause)}, model.BlockAWSError},
				"the close of a step (call made)":  {&engine.WriteError{Seq: 4, Intent: false, Err: exhausted(cause)}, model.BlockAWSResultUnknown},
				"the lease was lost on the INTENT": {&engine.WriteError{Seq: 4, Intent: true, Err: store.ErrLeaseLost}, model.BlockLeaseLost},
			} {
				if got := blockReasonOf(tc.err); got != tc.want {
					t.Errorf("%s: blockReasonOf = %s, want %s", what, got, tc.want)
				}
			}
		})
	}
}

// intentNotWritten says "the INTENT is proven absent" only for the INTENT write of a step that ran out of retries,
// with no row for that step and no alias touched. Every other shape of the failure keeps blocking.
func TestIntentNotWrittenNeedsEveryProof(t *testing.T) {
	_, s, x := notMoved(t)
	seq := x.kit.Engine.Next()
	exhausted := engine.Policy{MaxAttempts: 1}.RunWrite(t.Context(), &wrClock{}, func() error { return transient() }, nil)
	intent := &engine.WriteError{Seq: seq, Intent: true, Err: exhausted}

	if !x.intentNotWritten(intent) {
		t.Fatal("the INTENT write that ran out of retries, with no row and a clean ledger, must be proven absent")
	}
	// The write of the close of a step comes after the AWS call: never "nothing happened".
	if x.intentNotWritten(&engine.WriteError{Seq: seq, Intent: false, Err: exhausted}) {
		t.Fatal("the close of a step is not an INTENT that never landed")
	}
	// A lost lease or a failed condition is not an exhausted retry: the writer is not us any more.
	if x.intentNotWritten(&engine.WriteError{Seq: seq, Intent: true, Err: store.ErrLeaseLost}) {
		t.Fatal("a lost lease must never close the operation FAILED")
	}
	if x.intentNotWritten(exhausted) {
		t.Fatal("a write that is not the INTENT of a step must not be proven absent")
	}
	// The ledger HAS a row for that step (whatever its status): the INTENT is there.
	row := model.Step{Key: model.Key{PK: s.PK, SK: model.StepSK(x.opID, seq)}, Kind: model.StepPreflight, Status: model.StepConfirmed, Function: "x", Desired: "{}"}
	if err := s.Lease.Transact(t.Context(), store.Create(row)); err != nil {
		t.Fatal(err)
	}
	if x.intentNotWritten(intent) {
		t.Fatal("a ledger with a row for the step does not prove the INTENT absent")
	}
}

// Deploy, resume (both blockReasonOf) and rollback (recover.rollbackBlockReason, tested in package recover) use the
// same rule for a write that ran out of retries.
func TestBlockReasonOfAgreesWithTheSharedRuleOfRollback(t *testing.T) {
	exhausted := engine.Policy{MaxAttempts: 1}.RunWrite(t.Context(), &wrClock{}, func() error { return transient() }, nil)
	for _, err := range []error{
		&engine.WriteError{Seq: 2, Intent: false, Err: exhausted},
		&engine.WriteError{Seq: 2, Intent: true, Err: exhausted},
		exhausted,
	} {
		want, ok := recover.BlockReasonOfWriteFailure(err)
		if !ok || blockReasonOf(err) != want {
			t.Fatalf("blockReasonOf(%v) = %s, shared rule = %s", err, blockReasonOf(err), want)
		}
	}
}
