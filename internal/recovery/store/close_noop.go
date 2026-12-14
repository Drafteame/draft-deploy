package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// NoopInput describes the NOOP close of one operation: a re-run of the package that
// is already live whose plan has no change to make. Nothing in AWS moved, the
// generation does not move and no baseline is written.
type NoopInput struct {
	PK   string
	OpID string
	// OpRevision is the revision of the OP row the caller read.
	OpRevision int64
	// Fence is the lease the caller holds (owner and epoch).
	Fence Fence
	// BaseGeneration is STATE.generation the caller saw (OP.baseGeneration). It is a
	// CONDITION only: the generation is NOT changed.
	BaseGeneration int64
	// FromStatus is the status the OP has now: PENDING or RUNNING (default PENDING).
	FromStatus model.OpStatus
}

// NoopWrites returns the writes of the NOOP close: STATE (lease released exactly as
// in the FAILED close, generation and baseline untouched) and OP (status NOOP, phase
// DONE, closedGeneration NOT set, so no later lookup of "the operation that closed
// generation N" can find it).
func NoopWrites(in NoopInput) ([]Write, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	state := UpdateState(in.PK, in.Fence, failStateChanges(), Eq("generation", in.BaseGeneration), Eq("activeOperationId", in.OpID))
	op := UpdateRow(model.Key{PK: in.PK, SK: model.OpSK(in.OpID)}, in.OpRevision,
		[]Change{Set("status", model.OpNoop), Set("phase", model.PhaseDone)},
		Eq("direction", model.DirectionForward), Eq("status", in.fromStatus()), Eq("baseGeneration", in.BaseGeneration))
	return []Write{state, op}, nil
}

// CloseNoop ends the operation NOOP in one transaction. Results and retry contract
// are those of CloseFailed.
func (s *Store) CloseNoop(ctx context.Context, in NoopInput) (err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanClose)
	defer telemetry.EndWith(end, &err)()
	ws, err := NoopWrites(in)
	if err != nil {
		return err
	}
	info, err := s.TransactInfo(ctx, ws...)
	var tce *TransactionCanceledError
	telemetry.Annotate(ctx, telemetry.DBInfo{
		OwnWrite:         info.OwnReplay,
		TransactionItems: int64(info.Items),
		ConditionFailed:  errors.As(err, &tce) || info.OwnReplay,
	})
	return err
}

func (in NoopInput) fromStatus() model.OpStatus {
	if in.FromStatus == "" {
		return model.OpPending
	}
	return in.FromStatus
}

func (in NoopInput) validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: close noop: %s", ErrInvalidInput, fmt.Sprintf(format, a...))
	}
	switch {
	case in.PK == "" || in.OpID == "":
		return bad("PK and OpID are required")
	case in.Fence.Owner == "" || in.Fence.Epoch < 1:
		return bad("the fence needs the owner and epoch of the lease being released")
	case in.BaseGeneration < 0 || in.OpRevision < 0:
		return bad("negative generation or revision")
	case !model.CanFail(in.fromStatus(), model.DirectionForward):
		return bad("an op %s cannot end NOOP (only PENDING or RUNNING, forward)", in.fromStatus())
	}
	return nil
}
