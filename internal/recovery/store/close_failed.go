package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// FailInput describes the FAILED close of one operation (contract-12): a forward
// deploy that ended with NO traffic change. The caller must have established
// that (no alias moved, or a verified read proved the pending move was not
// applied); the store cannot know it.
type FailInput struct {
	PK   string
	OpID string
	// OpRevision is the revision of the OP row the caller read.
	OpRevision int64
	// Fence is the lease the caller holds (owner and epoch).
	Fence Fence
	// BaseGeneration is STATE.generation the caller saw (OP.baseGeneration). It
	// is a CONDITION only: the generation is NOT changed.
	BaseGeneration int64
	// FromStatus is the status the OP has now: PENDING or RUNNING (default
	// RUNNING). Direction is always FORWARD (model.CanFail).
	FromStatus model.OpStatus
	// Reason is mandatory and the writer owes its proof (model.FailReason):
	// every alias verified unmoved and the failed step verified not applied.
	// The store cannot check it. FailedStep is the ledger step to blame (0 = none).
	Reason     model.FailReason
	FailedStep int64
	// RequireAbsentStep, when > 0, adds a Check to the transaction: the STEP row with that number must NOT exist. It is for
	// the close that rests on "the INTENT of that step never landed": an INTENT that lands late (the answer of its last
	// attempt was lost) makes the close fail instead of leaving a FAILED op with an orphan INTENT row.
	RequireAbsentStep int64
}

// FailWrites returns the writes of the failed close, for a caller that runs
// them inside its own Transact. Order: STATE, OP (and the Check of RequireAbsentStep, if set). It returns ErrInvalidInput for
// bad input.
//
//  1. STATE, fenced by (Owner, Epoch): the lease is released exactly as S2's
//     Lease.ReleaseWrite does (Remove leaseOwner, leaseExpiresAt, leaseRunId and
//     activeOperationId; Set availability = AVAILABLE; leaseEpoch kept), with NO
//     extras: generation, baselineRef and baselineSha256 are not written (the
//     generation does not move and no baseline exists to reference). Conditions
//     generation = BaseGeneration and activeOperationId = OpID on top of the
//     fence. S1's own-write criterion applies as for any release: a retry after
//     a lost response succeeds only when the row holds the identity the write
//     leaves (owner empty, same epoch), availability AVAILABLE and every Remove
//     absent, AND the OP write is also ours (see 2).
//  2. OP, revision OpRevision: status FAILED, phase DONE, failReason and
//     failedStep (only if > 0), only if direction is FORWARD, status is still
//     FromStatus and baseGeneration is what the caller saw. The OP is written
//     only if the lease is still ours because the fence is a condition of write
//     1 in the same transaction. closedGeneration is NOT set.
func FailWrites(in FailInput) ([]Write, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	opKey := model.Key{PK: in.PK, SK: model.OpSK(in.OpID)}
	state := UpdateState(in.PK, in.Fence, failStateChanges(), Eq("generation", in.BaseGeneration), Eq("activeOperationId", in.OpID))
	opChanges := []Change{
		Set("status", model.OpFailed),
		Set("phase", model.PhaseDone),
		Set("failReason", in.Reason),
	}
	if in.FailedStep > 0 {
		opChanges = append(opChanges, Set("failedStep", in.FailedStep))
	}
	op := UpdateRow(opKey, in.OpRevision, opChanges,
		Eq("direction", model.DirectionForward), Eq("status", in.fromStatus()), Eq("baseGeneration", in.BaseGeneration))
	ws := []Write{state, op}
	if in.RequireAbsentStep > 0 {
		ws = append(ws, Check(model.Key{PK: in.PK, SK: model.StepSK(in.OpID, in.RequireAbsentStep)}, NotExists("kind")))
	}
	return ws, nil
}

// CloseFailed ends the operation FAILED in one transaction (all or nothing): the
// OP is marked FAILED and final, the lease is released and STATE is AVAILABLE
// again, generation and baseline are untouched and nothing is written to S3. It
// is the single path that G1 and R4 use to release the lease without raising
// the generation.
//
// Results are those of Close: nil when applied or already applied by this same
// call (a re-sent TransactInfo after ErrResultUnknown is recognised as our own
// write, so the caller may retry it a bounded number of times: it is idempotent);
// *TransactionCanceledError (ErrTransactionCanceled, nothing written) when the
// lease is not ours any more, another owner or epoch holds it, the generation
// moved, or the OP row changed; ErrInvalidInput; or a wrapped transient error to
// retry. The call is the span recovery.close (db.* attributes; db.own_write
// implies db.condition_failed).
//
// Retry contract (G1-B): a failed write here is almost always a transient
// DynamoDB error, so the caller re-sends the SAME FailInput a bounded number of
// times before it gives up and blocks. Re-sending is safe: FailWrites is
// deterministic, and if an earlier attempt was applied (its response was lost,
// ErrResultUnknown) the re-send is recognised as our own write (rule 4, S1) and
// returns nil without writing. Re-send only ErrResultUnknown and wrapped
// transient errors; never ErrTransactionCanceled (the lease or the OP is no
// longer ours: after it, read the OP before deciding) nor ErrInvalidInput. A
// re-send with another FailedStep is a different close, not a replay.
//
// Guards: it needs no 30 s margin. Like every DynamoDB write the fence decides
// (GuardWrite, reading B): a caller with the lease still current may close FAILED
// even with little time left; a caller that lost it is rejected by the fence.
func (s *Store) CloseFailed(ctx context.Context, in FailInput) (err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanClose)
	defer telemetry.EndWith(end, &err)()
	ws, err := FailWrites(in)
	if err != nil {
		return err
	}
	info, err := s.TransactInfo(ctx, ws...)
	var tce *TransactionCanceledError
	telemetry.Annotate(ctx, telemetry.DBInfo{
		OwnWrite:         info.OwnReplay,
		TransactionItems: int64(info.Items),
		ConditionFailed:  errors.As(err, &tce) || info.OwnReplay, // lost race or own write (DBInfo)
	})
	return err
}

// failStateChanges are the STATE changes of the failed close: S2's
// Lease.ReleaseWrite() with no extras (same order as closeStateChanges).
func failStateChanges() []Change {
	return []Change{
		Remove("leaseOwner"),
		Remove("leaseExpiresAt"),
		Remove("leaseRunId"),
		Remove("activeOperationId"),
		Set("availability", model.AvailabilityAvailable),
	}
}

func (in FailInput) fromStatus() model.OpStatus {
	if in.FromStatus == "" {
		return model.OpRunning
	}
	return in.FromStatus
}

func (in FailInput) validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: close failed: %s", ErrInvalidInput, fmt.Sprintf(format, a...))
	}
	switch {
	case in.PK == "" || in.OpID == "":
		return bad("PK and OpID are required")
	case in.Fence.Owner == "" || in.Fence.Epoch < 1:
		return bad("the fence needs the owner and epoch of the lease being released")
	case in.BaseGeneration < 0 || in.OpRevision < 0 || in.FailedStep < 0:
		return bad("negative generation, revision or step")
	case !in.Reason.Valid():
		return bad("reason %q is not a model.FailReason", in.Reason)
	case !model.CanFail(in.fromStatus(), model.DirectionForward):
		return bad("an op %s cannot end FAILED (only PENDING or RUNNING, forward)", in.fromStatus())
	}
	return nil
}
