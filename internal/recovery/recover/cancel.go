package recover

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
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

func init() {
	// Teach the telemetry error classes about the sentinels of cancel.
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrCancelInput):
			return telemetry.ClassValidation, true
		case errors.Is(err, ErrNothingToCancel):
			return telemetry.ClassNotFound, true
		case errors.Is(err, ErrCancelConflict):
			return telemetry.ClassConditionalFailed, true
		case errors.Is(err, ErrCancelBusy), errors.Is(err, ErrCannotCancel):
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}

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

// CancelBusyError is ErrCancelBusy with who holds the service. Its message
// names the owner and the run id of the holder: both are opaque ids (a lease
// owner string and "<github run>/<attempt>"), never secrets, and the operator
// needs them to know whom to wait for. As error.message they also reach the
// recovery.cancel span (a test pins this).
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
// StoreCancelLease (cancel_lease.go) is the implementation over *store.Store:
// Acquire takes the turn with Store.TakeTurn and Release gives it back with
// Lease.ReturnTurn. Neither changes availability or activeOperationId, so a
// service that cancel gives up on stays exactly as it was (BUSY, BLOCKED, or
// AVAILABLE with an open operation), and its previous lease attributes, expired,
// are put back so a later takeover asks GitHub about the real previous run. S2's
// Acquire/Release are NOT used here: Acquire needs AVAILABLE and Release frees
// the service and removes activeOperationId.
type CancelLease interface {
	Acquire(ctx context.Context, pk, owner, runID string) (store.Fence, error)
	Release(ctx context.Context, pk string, fence store.Fence) error
}

// cancelReleaseTimeout bounds giving the turn back after an error.
const cancelReleaseTimeout = 15 * time.Second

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
	// Reason is why the operation is cancelled. Required; one plain line of at
	// most MaxAdoptReasonBytes (ValidateAdoptReason).
	Reason string
	// Actor signs the closure in the OP row (cancelActor). The type only builds
	// a hash or a role (telemetry.ActorHash, telemetry.ActorRole), never a name
	// or an email. The zero Actor writes no cancelActor.
	Actor telemetry.Actor
}

// CancelActorFromEnv derives the actor of a cancel the way adopt finds who acts:
// the GitHub login that triggered this run, else the one that started the
// workflow. What is kept is only its hash; with neither variable (a laptop) the
// actor is the role "operator". The login itself is never stored.
func CancelActorFromEnv(getenv func(string) string) telemetry.Actor {
	for _, k := range []string{"GITHUB_TRIGGERING_ACTOR", "GITHUB_ACTOR"} {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return telemetry.ActorHash(v)
		}
	}
	return telemetry.ActorRole(telemetry.RoleOperator)
}

// validateCancelReason applies the reason rules of adopt. An empty reason keeps
// the message of cancel; any other rule broken wraps ErrCancelInput.
func validateCancelReason(reason string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("%w: --reason is required", ErrCancelInput)
	}
	if err := ValidateAdoptReason(reason); err != nil {
		return fmt.Errorf("%w: --reason: %w", ErrCancelInput, err)
	}
	return nil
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
//
// Telemetry: it opens deploy (deploy.command=cancel, linked to the first
// run of the operation through Op.TraceParent) and, inside it, recovery.cancel.
// Neither carries the reason or the actor (they go only to the OP row): a free
// text could hold personal data.
func (c *Canceller) Cancel(ctx context.Context, req CancelRequest) (res CancelResult, err error) {
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{
		Command: telemetry.CommandCancel, Service: req.Service, Stage: req.Stage,
	}, c.previousTraceParent(ctx, req))
	defer telemetry.EndWith(endRun, &err)()
	ctx, endCancel := telemetry.Start(ctx, telemetry.SpanCancel)
	defer telemetry.EndWith(endCancel, &err)()
	defer func() { cancelFinishRun(ctx, err) }()

	return c.cancel(ctx, req)
}

// previousTraceParent reads Op.TraceParent of the open operation, best effort:
// any failure gives "" (no link) and the real reads below report their errors.
func (c *Canceller) previousTraceParent(ctx context.Context, req CancelRequest) string {
	if cancelValidate(req) != nil {
		return "" // an invalid request touches nothing, not even a read
	}
	pk := model.PartitionKey(req.Account, req.Region, req.Service, req.Stage)
	st, err := c.store.GetState(ctx, pk)
	if err != nil || st.ActiveOperationID == "" {
		return ""
	}
	op, err := c.store.GetOp(ctx, pk, st.ActiveOperationID)
	if err != nil {
		return ""
	}
	return op.TraceParent
}

// cancelFinishRun writes deploy.outcome on deploy for the cases the
// catalog can express: busy and failed. A successful cancel leaves it unset
// (there is no "canceled" outcome in the catalog).
func cancelFinishRun(ctx context.Context, err error) {
	switch {
	case err == nil:
	case errors.Is(err, ErrCancelBusy):
		telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeBusy})
	default:
		telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeFailed})
	}
}

// cancelValidate checks the request without reading anything.
func cancelValidate(req CancelRequest) error {
	if err := validateCancelReason(req.Reason); err != nil {
		return err
	}
	if req.Service == "" || req.Stage == "" || req.Owner == "" {
		return fmt.Errorf("%w: service, stage and owner are required", ErrCancelInput)
	}
	return nil
}

func (c *Canceller) cancel(ctx context.Context, req CancelRequest) (res CancelResult, err error) {
	if err := cancelValidate(req); err != nil {
		return CancelResult{}, err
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
			telemetry.UpdateRun(ctx, telemetry.RunInfo{OpID: pre.ActiveOperationID})
			busy := c.busy(ctx, pk, req, pre)
			var b *CancelBusyError
			if errors.As(busy, &b) {
				telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseBusy, HolderRunID: b.RunID})
			}
			return CancelResult{}, busy
		}
		err = fmt.Errorf("acquiring the reservation of %s/%s: %w", req.Service, req.Stage, err)
		if acquireResultUnknown(err) {
			// The write may have landed and only its answer was lost: the turn can be ours and nobody holds its fence.
			err = errors.Join(err, c.returnUnknownTurn(ctx, pk, req))
		}
		return CancelResult{}, err
	}
	telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseAcquired, Epoch: fence.Epoch})
	telemetry.UpdateRun(ctx, telemetry.RunInfo{LeaseEpoch: fence.Epoch})
	// Give the turn back on every path that does not close the operation: an error, and also a panic. A lease left
	// held would block the service for LeaseDuration. It runs even when ctx is already done (a cancelled context is the
	// likeliest reason to be here), so it has a context of its own.
	closed := false
	defer func() {
		if closed {
			return
		}
		rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), cancelReleaseTimeout)
		defer stop()
		if relErr := c.lease.Release(rctx, pk, fence); relErr != nil && !errors.Is(relErr, store.ErrConditionFailed) {
			err = errors.Join(err, fmt.Errorf("releasing the reservation: %w", relErr))
		}
	}()
	res, err = c.cancelHeld(ctx, pk, req, fence)
	if err != nil {
		return CancelResult{}, err
	}
	closed = true
	return res, nil
}

// acquireResultUnknown says whether Acquire may have taken the turn without telling: the write has an unknown result, or
// the call ran out of time.
func acquireResultUnknown(err error) bool {
	return errors.Is(err, store.ErrResultUnknown) || errors.Is(err, context.DeadlineExceeded)
}

// returnUnknownTurn reads STATE back after an Acquire of unknown result and, when the lease is ours (same owner and run),
// takes it again (the store answers with the turn we already hold) and gives it back. A lease of someone else is left alone.
func (c *Canceller) returnUnknownTurn(ctx context.Context, pk string, req CancelRequest) error {
	rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), cancelReleaseTimeout)
	defer stop()
	st, err := c.store.GetState(rctx, pk)
	if err != nil {
		return fmt.Errorf("reading state to give the turn back: %w", err)
	}
	if st.LeaseOwner != req.Owner || st.LeaseRunID != req.RunID {
		return nil
	}
	fence, err := c.lease.Acquire(rctx, pk, req.Owner, req.RunID)
	if err != nil {
		return fmt.Errorf("taking the turn again to give it back: %w", err)
	}
	if err := c.lease.Release(rctx, pk, fence); err != nil && !errors.Is(err, store.ErrConditionFailed) {
		return fmt.Errorf("releasing the reservation: %w", err)
	}
	return nil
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
	telemetry.UpdateRun(ctx, telemetry.RunInfo{
		OpID: opID, OpKind: op.Kind, Direction: op.Direction, BaseGeneration: op.BaseGeneration,
	})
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

	// The audit fields go in the same fenced transaction that closes the op.
	closeOp := []store.Change{
		store.Set("status", model.OpCancelled),
		store.Set("phase", model.PhaseDone),
		store.Set("cancelReason", strings.TrimSpace(req.Reason)),
	}
	if actor := req.Actor.String(); actor != "" {
		closeOp = append(closeOp, store.Set("cancelActor", actor))
	}
	err = c.store.Transact(ctx,
		store.UpdateRow(model.Key{PK: pk, SK: model.OpSK(opID)}, op.Revision, closeOp, store.Eq("status", op.Status)),
		store.UpdateState(pk, fence, []store.Change{
			store.Set("availability", model.AvailabilityAvailable),
			store.Remove("activeOperationId"),
			store.Remove("leaseOwner"),
			store.Remove("leaseRunId"),
			store.Remove("leaseExpiresAt"),
		}, store.Eq("activeOperationId", opID), store.Eq("generation", state.Generation)),
	)
	telemetry.Annotate(ctx, telemetry.DBInfo{
		TransactionItems: 2,
		ConditionFailed:  errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed),
	})
	if err != nil {
		if errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) {
			return CancelResult{}, fmt.Errorf("%w: operation %s of %s/%s: %w", ErrCancelConflict, opID, req.Service, req.Stage, err)
		}
		return CancelResult{}, fmt.Errorf("closing operation %s: %w", opID, err)
	}
	return CancelResult{OperationID: opID, Generation: state.Generation, Reason: strings.TrimSpace(req.Reason)}, nil
}
