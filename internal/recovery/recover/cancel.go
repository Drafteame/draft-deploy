package recover

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Errors of `cancel`. Test them with errors.Is / errors.As.
var (
	// ErrCancelInput: the request is incomplete (no reason, no service).
	ErrCancelInput = errors.New("invalid cancel request")
	// ErrNothingToCancel: the service has no open operation.
	ErrNothingToCancel = errors.New("nothing to cancel")
	// ErrCannotCancel: AWS may have been touched; use resume or rollback.
	// The concrete error is *CannotCancelError.
	ErrCannotCancel = errors.New("cannot cancel")
	// ErrCancelBusy: another process holds the reservation of the service.
	// The concrete error is *CancelBusyError.
	ErrCancelBusy = errors.New("service is busy")
	// ErrCancelConflict: the service changed while cancel was closing it; the
	// cancel did not apply. Run status and decide again.
	ErrCancelConflict = errors.New("the service changed while cancelling")
)

// CancelTouchedStep is a step that may have called AWS.
type CancelTouchedStep struct {
	Number int64
	Kind   model.StepKind
	Status model.StepStatus
}

// CannotCancelError is ErrCannotCancel with the steps that block the cancel.
type CannotCancelError struct {
	Service, Stage string
	OperationID    string
	// Reason is set when the cancel is refused for a reason other than steps
	// (the operation is rolling back).
	Reason string
	Steps  []CancelTouchedStep
}

// Error implements error.
func (e *CannotCancelError) Error() string {
	var parts []string
	for _, s := range e.Steps {
		parts = append(parts, fmt.Sprintf("%d %s %s", s.Number, s.Kind, s.Status))
	}
	why := e.Reason
	if len(parts) > 0 {
		why = "AWS may already have been changed by step(s) " + strings.Join(parts, ", ")
	}
	return fmt.Sprintf("cannot cancel operation %s of %s/%s: %s; use `draft-deploy resume` to finish it or `draft-deploy rollback` to go back (ErrCannotCancel)",
		e.OperationID, e.Service, e.Stage, why)
}

// Is makes errors.Is(err, ErrCannotCancel) true.
func (e *CannotCancelError) Is(target error) bool { return target == ErrCannotCancel }

// CancelBusyError is ErrCancelBusy with who holds the service.
type CancelBusyError struct {
	Service, Stage string
	OperationID    string
	Owner, RunID   string
	ExpiresAtMs    int64
}

// Error implements error.
func (e *CancelBusyError) Error() string {
	return fmt.Sprintf("%s/%s is busy with deploy %s (owner %s, run %s)", e.Service, e.Stage,
		statusOr(e.OperationID, "unknown"), statusOr(e.Owner, "unknown"), statusOr(e.RunID, "unknown"))
}

// Is makes errors.Is(err, ErrCancelBusy) true.
func (e *CancelBusyError) Is(target error) bool { return target == ErrCancelBusy }

// CancelLease is the part of the reservation (S2, G1) that cancel needs.
// Cancel takes the lease like any command: nothing is read for a decision or
// written before holding it.
//
// Acquire returns the fence of the new turn. When another process holds a live
// reservation it must return an error for which errors.Is(err,
// store.ErrConditionFailed) or errors.Is(err, store.ErrTransactionCanceled) is
// true (the store's own errors); any other error is treated as a failure, not
// as "busy". Acquire must also succeed over an expired reservation or a
// blocked service nobody runs. Release gives the turn back without touching
// anything else and is called only when cancel gives up after acquiring.
//
// KNOWN GAP: S2's lease does NOT satisfy this interface today. S2's Acquire
// requires availability AVAILABLE, and S2's Release removes activeOperationId
// and sets AVAILABLE; calling that Release after cancel gives up would free a
// service that still has an open operation. Cancel therefore keeps refusing to
// run (the command's newLease is unwired) until S2/G1 offer two primitives:
// "take the turn without changing availability or activeOperationId" and "give
// the turn back" that only removes the lease* attributes. For a BUSY or BLOCKED
// service with an expired lease the turn would come from TakeOver plus
// Lease.Fence(). The primitive is a contract request, not defined here.
type CancelLease interface {
	Acquire(ctx context.Context, pk, owner, runID string) (store.Fence, error)
	Release(ctx context.Context, pk string, fence store.Fence) error
}

// cancelStore is what cancel needs from *store.Store.
type cancelStore interface {
	StatusStore
	Transact(ctx context.Context, ws ...store.Write) error
}

// Canceller closes operations that have not touched AWS.
type Canceller struct {
	store cancelStore
	lease CancelLease
}

// NewCanceller returns a Canceller. st is normally a *store.Store.
func NewCanceller(st cancelStore, lease CancelLease) *Canceller {
	return &Canceller{store: st, lease: lease}
}

// CancelRequest is one `cancel`.
type CancelRequest struct {
	Account, Region, Service, Stage string
	// Owner is the lease owner string of this process (unique per process).
	Owner string
	// RunID is "<github run>/<attempt>", or "local".
	RunID string
	// Reason is why the operation is cancelled. Required.
	Reason string
}

// CancelResult says what cancel closed.
type CancelResult struct {
	OperationID string
	Generation  int64
	Reason      string
}

// cancelReadOnly says whether a step kind only reads AWS. PREFLIGHT is the
// only one: observation of AWS writes no step. Every other kind may have
// changed something, and its INTENT is written before the call, so even an
// INTENT row proves nothing about whether the call left.
func cancelReadOnly(k model.StepKind) bool { return k == model.StepPreflight }

// Cancel closes the open operation of the service as CANCELLED and frees the
// service, only if no step may have touched AWS. The OP and STATE change in one
// transaction under the fence; the generation does not move (nothing deployed).
func (c *Canceller) Cancel(ctx context.Context, req CancelRequest) (CancelResult, error) {
	if strings.TrimSpace(req.Reason) == "" {
		return CancelResult{}, fmt.Errorf("%w: --reason is required", ErrCancelInput)
	}
	if req.Service == "" || req.Stage == "" || req.Owner == "" {
		return CancelResult{}, fmt.Errorf("%w: service, stage and owner are required", ErrCancelInput)
	}
	pk := model.PartitionKey(req.Account, req.Region, req.Service, req.Stage)
	pre, err := c.store.GetState(ctx, pk)
	if errors.Is(err, store.ErrNotFound) {
		return CancelResult{}, fmt.Errorf("%w: %s/%s has no recorded state", ErrNothingToCancel, req.Service, req.Stage)
	}
	if err != nil {
		return CancelResult{}, fmt.Errorf("reading state of %s/%s: %w", req.Service, req.Stage, err)
	}
	if pre.ActiveOperationID == "" {
		return CancelResult{}, fmt.Errorf("%w: %s/%s has no open operation", ErrNothingToCancel, req.Service, req.Stage)
	}

	fence, err := c.lease.Acquire(ctx, pk, req.Owner, req.RunID)
	if err != nil {
		if errors.Is(err, store.ErrConditionFailed) || errors.Is(err, store.ErrTransactionCanceled) {
			return CancelResult{}, c.busy(ctx, pk, req, pre)
		}
		return CancelResult{}, fmt.Errorf("acquiring the reservation of %s/%s: %w", req.Service, req.Stage, err)
	}
	res, err := c.cancelHeld(ctx, pk, req, fence)
	if err != nil {
		if relErr := c.lease.Release(ctx, pk, fence); relErr != nil && !errors.Is(relErr, store.ErrConditionFailed) {
			err = errors.Join(err, fmt.Errorf("releasing the reservation: %w", relErr))
		}
		return CancelResult{}, err
	}
	return res, nil
}

// busy builds the "busy" error from a fresh read of who holds the service.
func (c *Canceller) busy(ctx context.Context, pk string, req CancelRequest, fallback model.State) error {
	st, err := c.store.GetState(ctx, pk)
	if err != nil {
		st = fallback
	}
	return &CancelBusyError{
		Service: req.Service, Stage: req.Stage, OperationID: st.ActiveOperationID,
		Owner: st.LeaseOwner, RunID: st.LeaseRunID, ExpiresAtMs: st.LeaseExpiresAt,
	}
}

// cancelHeld runs with the reservation: every read below is stable because a
// writer holding an older fence is rejected.
func (c *Canceller) cancelHeld(ctx context.Context, pk string, req CancelRequest, fence store.Fence) (CancelResult, error) {
	state, err := c.store.GetState(ctx, pk)
	if err != nil {
		return CancelResult{}, fmt.Errorf("reading state of %s/%s: %w", req.Service, req.Stage, err)
	}
	if state.ActiveOperationID == "" {
		return CancelResult{}, fmt.Errorf("%w: %s/%s has no open operation", ErrNothingToCancel, req.Service, req.Stage)
	}
	opID := state.ActiveOperationID
	op, err := c.store.GetOp(ctx, pk, opID)
	if err != nil {
		return CancelResult{}, fmt.Errorf("reading operation %s: %w", opID, err)
	}
	if op.Status.IsFinal() {
		return CancelResult{}, fmt.Errorf("%w: operation %s is already %s", ErrNothingToCancel, opID, op.Status)
	}
	refuse := &CannotCancelError{Service: req.Service, Stage: req.Stage, OperationID: opID}
	if op.Direction == model.DirectionRollback || op.Status == model.OpRollingBack {
		refuse.Reason = "the operation is rolling back, so AWS was already changed"
		return CancelResult{}, refuse
	}
	steps, err := c.store.ListSteps(ctx, pk, opID)
	if err != nil {
		return CancelResult{}, fmt.Errorf("reading steps of %s: %w", opID, err)
	}
	for _, s := range steps {
		if !cancelReadOnly(s.Kind) {
			st := statusStepOf(s)
			refuse.Steps = append(refuse.Steps, CancelTouchedStep{Number: st.Number, Kind: s.Kind, Status: s.Status})
		}
	}
	if len(refuse.Steps) > 0 {
		return CancelResult{}, refuse
	}

	err = c.store.Transact(ctx,
		store.UpdateRow(model.Key{PK: pk, SK: model.OpSK(opID)}, op.Revision, []store.Change{
			store.Set("status", model.OpCancelled),
			store.Set("phase", model.PhaseDone),
		}, store.Eq("status", op.Status)),
		store.UpdateState(pk, fence, []store.Change{
			store.Set("availability", model.AvailabilityAvailable),
			store.Remove("activeOperationId"),
			store.Remove("leaseOwner"),
			store.Remove("leaseRunId"),
			store.Remove("leaseExpiresAt"),
		}, store.Eq("activeOperationId", opID), store.Eq("generation", state.Generation)),
	)
	if err != nil {
		if errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) {
			return CancelResult{}, fmt.Errorf("%w: operation %s of %s/%s: %w", ErrCancelConflict, opID, req.Service, req.Stage, err)
		}
		return CancelResult{}, fmt.Errorf("closing operation %s: %w", opID, err)
	}
	return CancelResult{OperationID: opID, Generation: state.Generation, Reason: strings.TrimSpace(req.Reason)}, nil
}
