package recover

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of Block; distinguish them with errors.Is / errors.As.
var (
	// ErrInvalidBlock: the input is malformed (no op, unknown reason, negative
	// step). Nothing was written. Telemetry class: validation.
	ErrInvalidBlock = errors.New("recover: invalid block request")
	// ErrNotBlockable: the op is final or already BLOCKED, so there is nothing to
	// block. Nothing was written. Telemetry class: conflict.
	ErrNotBlockable = errors.New("recover: operation cannot be blocked")
)

// NotBlockableError says which op and status refused the block.
type NotBlockableError struct {
	OpID   string
	Status model.OpStatus
}

func (e *NotBlockableError) Error() string {
	return fmt.Sprintf("%v: %s is %s", ErrNotBlockable, e.OpID, e.Status)
}

// Unwrap lets errors.Is match ErrNotBlockable.
func (e *NotBlockableError) Unwrap() error { return ErrNotBlockable }

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrInvalidBlock):
			return telemetry.ClassValidation, true
		case errors.Is(err, ErrNotBlockable):
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}

// BlockInput says what to block and why.
type BlockInput struct {
	// OpID is the active operation of the lease.
	OpID string
	// Reason is the closed code of OP.blockReason. G1 maps what failed to it.
	Reason model.BlockReason
	// Step is OP.blockedStep: the sequence number of the doubtful step, 0 when
	// the op blocked before any step (DRIFT, UNSUPPORTED_CHANGE).
	Step int64
	// Detail is OP.blockDetail: one short line of what blocked it (bounded to MaxBlockDetail bytes). Empty removes a stale one.
	Detail string
}

// MaxBlockDetail bounds OP.blockDetail.
const MaxBlockDetail = 600

// blockable lists the op statuses that can become BLOCKED. A rollback that
// fails also blocks (an op ends FAILED only through store.CloseFailed, when no traffic ever changed: contract-12); its direction stays ROLLBACK.
var blockable = []model.OpStatus{model.OpPending, model.OpRunning, model.OpRollingBack}

func isBlockable(s model.OpStatus) bool {
	for _, b := range blockable {
		if s == b {
			return true
		}
	}
	return false
}

// Block leaves the service BLOCKED with a reason and a step (SPEC: "a failure
// leaves the op BLOCKED until someone decides"). It is ONE transaction, fenced
// with the lease (Lease.TransactStateInfo):
//
//   - STATE: availability BUSY -> BLOCKED. activeOperationId stays: the op still
//     owns the service.
//   - OP: status -> BLOCKED, blockReason, blockedStep (absent when Step is 0)
//     and blockedAt (epoch ms UTC, the store clock; `status` shows it as `since`).
//
// It does NOT change leaseOwner, leaseEpoch nor leaseExpiresAt: a legitimate
// takeover (R2) enters over a BLOCKED service, and a process that lost the lease
// cannot block (the fence refuses the whole write: ErrLeaseLost, nothing
// changes). It uses GuardWrite, not Guard: blocking with less than 30 s of lease
// left is still allowed because it is a DynamoDB write, not an AWS change.
//
// Order of the errors: ErrInvalidBlock (input, nothing read), then the read of the
// OP (store.ErrNotFound with a clear message when it has no row), then
// ErrNotBlockable (final or already BLOCKED), then the transaction: ErrLeaseLost
// (the fence), or store.ErrTransactionCanceled when STATE is not BUSY for this op
// or the OP changed after it was read (stale revision). Nothing is written in any
// of them.
//
// An answer lost on the wire is recognised as our own write (S1, rule 4) and
// returns nil. The db.* attributes are written on the span in ctx (the caller's,
// deploy); Block opens no span of its own, and the `blocked` event with
// deploy.block.* belongs to G1.
func Block(ctx context.Context, s *store.Store, l *store.Lease, in BlockInput) (err error) {
	if err := validate(in); err != nil {
		return err
	}
	op, err := s.GetOp(ctx, l.PK, in.OpID)
	if errors.Is(err, store.ErrNotFound) {
		// STATE can point at an op that has no row: an onboarding interrupted
		// after reserving the service (op-0). There is nothing to block.
		return fmt.Errorf("recover: op %s has no OP row (onboarding interrupted?); nothing to block: %w", in.OpID, err)
	}
	if err != nil {
		return fmt.Errorf("recover: read op %s: %w", in.OpID, err)
	}
	if !isBlockable(op.Status) {
		return &NotBlockableError{OpID: in.OpID, Status: op.Status}
	}
	opChanges := []store.Change{
		store.Set("status", model.OpBlocked),
		store.Set("blockReason", in.Reason),
		store.Set("blockedAt", s.NowMillis()),
	}
	if d := in.Detail; d != "" {
		if len(d) > MaxBlockDetail {
			d = d[:MaxBlockDetail]
		}
		opChanges = append(opChanges, store.Set("blockDetail", strings.ToValidUTF8(d, "")))
	} else {
		opChanges = append(opChanges, store.Remove("blockDetail"))
	}
	if in.Step > 0 {
		opChanges = append(opChanges, store.Set("blockedStep", in.Step))
	} else {
		opChanges = append(opChanges, store.Remove("blockedStep")) // no stale step from an earlier block
	}
	stateConds := []store.Cond{
		store.Eq("availability", model.AvailabilityBusy),
		store.Eq("activeOperationId", in.OpID),
	}
	opConds := store.Or(
		store.Eq("status", model.OpPending),
		store.Eq("status", model.OpRunning),
		store.Eq("status", model.OpRollingBack),
	)
	info, err := l.TransactStateInfo(ctx,
		[]store.Change{store.Set("availability", model.AvailabilityBlocked)}, stateConds,
		store.UpdateRow(model.Key{PK: l.PK, SK: model.OpSK(in.OpID)}, op.Revision, opChanges, opConds))
	annotateDB(ctx, info, err)
	return err
}

func validate(in BlockInput) error {
	switch {
	case in.OpID == "":
		return fmt.Errorf("%w: no operation id", ErrInvalidBlock)
	case !validReason(in.Reason):
		return fmt.Errorf("%w: unknown reason %q", ErrInvalidBlock, in.Reason)
	case in.Step < 0:
		return fmt.Errorf("%w: negative step %d", ErrInvalidBlock, in.Step)
	}
	return nil
}

// annotateDB writes DBInfo on the span in ctx for a write that was sent.
// db.condition_failed is true for a refused write and for an own replay.
func annotateDB(ctx context.Context, info store.WriteInfo, err error) {
	if info.Items == 0 {
		return // refused before reaching DynamoDB
	}
	failed := errors.Is(err, store.ErrConditionFailed) || errors.Is(err, store.ErrTransactionCanceled) || info.OwnReplay
	telemetry.Annotate(ctx, telemetry.DBInfo{ConditionFailed: failed, OwnWrite: info.OwnReplay, TransactionItems: int64(info.Items)})
}
