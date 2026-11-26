package recover

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// AdoptRunDeps adds what the command needs to take the lease of a BLOCKED service.
type AdoptRunDeps struct {
	AdoptDeps
	// GitHub confirms that the run that holds a BLOCKED service ended (takeover).
	GitHub awsapi.GitHub
}

// AdoptRequest is one `adopt` command.
type AdoptRequest struct {
	PK, Service, Stage, Alias string
	// OpID optionally names the operation to adopt (see AdoptInput.OpID).
	OpID          string
	Actor, Reason string
	// Repo is "owner/name": the repository whose run holds a BLOCKED service.
	Repo string
	// Owner is this process (store.NewOwner).
	Owner store.Owner
	// PollEvery and WaitMax bound the wait of takeover; Sleep is its clock seam.
	PollEvery, WaitMax time.Duration
	Sleep              func(ctx context.Context, d time.Duration) error
}

// RunAdopt is the `adopt` command inside the recovery.run of the command
// (deploy.command=adopt, linked to the first run of the operation through
// Op.TraceParent). It takes the lease by the way the state of the service says:
//
//   - BLOCKED: takeover (R2): the lease must have expired and GitHub must say the
//     run that held it ended; the TAKEOVER step records it. Then Adopt closes the
//     blocked operation ADOPTED.
//   - AVAILABLE: nobody is stuck (an emergency change by hand, drift found before
//     any deploy): adopt reserves the service with an ADOPT operation of its own,
//     adopts, and closes that operation ADOPTED.
//   - BUSY: refused (ErrAdoptBusy): a deploy that runs is not adopted. Wait for it,
//     or takeover and resume it.
//
// The input is validated before anything is read: no reason, or no actor, never
// reaches DynamoDB.
func RunAdopt(ctx context.Context, d AdoptRunDeps, req AdoptRequest) (res AdoptResult, err error) {
	in := AdoptInput{PK: req.PK, Service: req.Service, Stage: req.Stage, Alias: req.Alias, OpID: req.OpID, Actor: req.Actor, Reason: req.Reason}
	previous := ""
	if err := validateAdopt(d.AdoptDeps, in, false); err == nil && d.Store != nil {
		previous = previousTraceParent(ctx, d.Store, req.PK)
	}
	ctx, end := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandAdopt, Service: req.Service, Stage: req.Stage}, previous)
	defer telemetry.EndWith(end, &err)()
	defer func() { adoptFinishRun(ctx, err) }()

	if err := validateAdopt(d.AdoptDeps, in, false); err != nil {
		return AdoptResult{}, err
	}
	if req.Owner.Name == "" {
		return AdoptResult{}, fmt.Errorf("%w: adopt needs the owner of this process (store.NewOwner)", ErrAdoptInput)
	}
	state, err := d.Store.GetState(ctx, req.PK)
	if errors.Is(err, store.ErrNotFound) {
		return AdoptResult{}, fmt.Errorf("%w: %s/%s has no recorded state", ErrNotAdoptable, req.Service, req.Stage)
	}
	if err != nil {
		return AdoptResult{}, fmt.Errorf("adopt: read state: %w", err)
	}
	if err := refuseBeforeLease(ctx, d.Store, req, state); err != nil {
		return AdoptResult{}, err
	}
	switch state.Availability {
	case model.AvailabilityBlocked:
		if d.GitHub == nil {
			return AdoptResult{}, fmt.Errorf("%w: a BLOCKED service is taken over only after GitHub confirms its run ended: a GitHub token is required", ErrAdoptInput)
		}
		take, err := Takeover(ctx, d.Store, d.GitHub, TakeoverInput{
			PK: req.PK, Repo: req.Repo, Owner: req.Owner, PollEvery: req.PollEvery, WaitMax: req.WaitMax, Sleep: req.Sleep,
		})
		if err != nil {
			return AdoptResult{}, err
		}
		telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseAcquired, Epoch: take.Lease.Epoch})
		telemetry.UpdateRun(ctx, telemetry.RunInfo{OpID: take.OpID, LeaseEpoch: take.Lease.Epoch})
		in.Lease = take.Lease
		return Adopt(ctx, d.AdoptDeps, in)
	case model.AvailabilityAvailable:
		return adoptFree(ctx, d.AdoptDeps, req.Owner, state, in)
	}
	return AdoptResult{}, busyError(state)
}

func busyError(state model.State) error {
	return &AdoptBusyError{OpID: state.ActiveOperationID, Owner: state.LeaseOwner, RunID: state.LeaseRunID, ExpiresAtMs: state.LeaseExpiresAt}
}

// previousTraceParent reads Op.TraceParent of the active operation, best effort.
func previousTraceParent(ctx context.Context, st AdoptStore, pk string) string {
	state, err := st.GetState(ctx, pk)
	if err != nil || state.ActiveOperationID == "" {
		return ""
	}
	op, err := st.GetOp(ctx, pk, state.ActiveOperationID)
	if err != nil {
		return ""
	}
	return op.TraceParent
}

// refuseBeforeLease runs the refusals that need no lease, so an adoption that
// cannot happen writes nothing (not even a takeover step): a named operation that
// is final, an operation that is not the active one, an interrupted onboarding.
func refuseBeforeLease(ctx context.Context, st AdoptStore, req AdoptRequest, state model.State) error {
	if req.OpID != "" && req.OpID != state.ActiveOperationID {
		in := AdoptInput{PK: req.PK}
		if err := refuseFinalOp(ctx, st, in, req.OpID); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s is not the operation that holds the service (%s)", ErrNotAdoptable, req.OpID, statusOr(state.ActiveOperationID, "none"))
	}
	if state.ActiveOperationID == "" {
		return nil
	}
	op, err := st.GetOp(ctx, req.PK, state.ActiveOperationID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: operation %s has no row (an interrupted onboarding?): use `draft-deploy resume`", ErrNotAdoptable, state.ActiveOperationID)
	case err != nil:
		return fmt.Errorf("adopt: read operation %s: %w", state.ActiveOperationID, err)
	case op.Status.IsFinal():
		return finalOpError(state.ActiveOperationID, op.Status)
	}
	return nil
}

// adoptFree adopts a service nobody is stuck on: it reserves the service with an
// ADOPT operation, adopts, and gives the service back if anything fails.
func adoptFree(ctx context.Context, d AdoptDeps, owner store.Owner, state model.State, in AdoptInput) (AdoptResult, error) {
	lease, opID, err := reserveAdoptOp(ctx, d.Store, state, owner, in.PK)
	if err != nil {
		return AdoptResult{}, err
	}
	telemetry.UpdateRun(ctx, telemetry.RunInfo{OpID: opID, OpKind: model.OpKindAdopt, Direction: model.DirectionForward, LeaseEpoch: lease.Epoch, BaseGeneration: state.Generation})
	in.Lease = lease
	res, err := Adopt(ctx, d, in)
	if err != nil {
		// Nothing was applied: give the service back instead of leaving it BUSY
		// until the lease expires.
		if rerr := abandonAdoptOp(ctx, d.Store, in.PK, opID, lease); rerr != nil {
			err = errors.Join(err, fmt.Errorf("giving the service back: %w", rerr))
		}
		return AdoptResult{}, err
	}
	return res, nil
}

// reserveAdoptOp takes the lease of an AVAILABLE service for an ADOPT operation of
// its own: STATE and OP in ONE transaction (rule 2), conditional on the
// generation that was read, so of two simultaneous reservations one wins.
func reserveAdoptOp(ctx context.Context, st AdoptStore, state model.State, owner store.Owner, pk string) (_ *store.Lease, opID string, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanLeaseAcquire)
	defer telemetry.EndWith(end, &err)()
	opID = "op-" + store.NewExecID()[:16]
	w, lease, err := st.AcquireWrite(state, owner, state.Generation, opID)
	if err != nil {
		return nil, "", err
	}
	op := model.Op{
		Key: model.Key{PK: pk, SK: model.OpSK(opID)}, Kind: model.OpKindAdopt, Status: model.OpRunning, Phase: model.PhaseObserving,
		Direction: model.DirectionForward, Revision: 1, BaseGeneration: state.Generation, TraceParent: telemetry.TraceParent(ctx),
	}
	var info store.WriteInfo
	for range maxAdoptUnknownTries {
		if info, err = st.TransactInfo(ctx, w, store.Create(op)); !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	telemetry.Annotate(ctx, telemetry.DBInfo{
		OwnWrite: info.OwnReplay, TransactionItems: int64(info.Items),
		ConditionFailed: errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) || info.OwnReplay,
	})
	if err != nil {
		if errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) {
			cur, _ := store.CurrentState(err)
			telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseBusy, HolderRunID: cur.LeaseRunID})
			if cur.PK != "" && cur.Availability != model.AvailabilityAvailable {
				return nil, "", busyError(cur)
			}
			return nil, "", fmt.Errorf("%w: reserving %s: %w", ErrAdoptConflict, pk, err)
		}
		return nil, "", fmt.Errorf("adopt: reserve the service: %w", err)
	}
	telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseAcquired, Epoch: lease.Epoch})
	return lease, opID, nil
}

// abandonAdoptOp closes the ADOPT operation this process opened as CANCELLED and
// releases the service, in one fenced transaction: adopt gave up before applying
// anything.
func abandonAdoptOp(ctx context.Context, st AdoptStore, pk, opID string, lease *store.Lease) error {
	// The caller's context may be the reason adopt gave up: release with its values
	// but without its cancellation.
	ctx = context.WithoutCancel(ctx)
	op, err := st.GetOp(ctx, pk, opID)
	if err != nil {
		return err
	}
	_, err = st.TransactInfo(ctx,
		lease.ReleaseWrite(),
		store.UpdateRow(model.Key{PK: pk, SK: model.OpSK(opID)}, op.Revision, []store.Change{
			store.Set("status", model.OpCancelled), store.Set("phase", model.PhaseDone),
		}, store.Eq("status", model.OpRunning)),
	)
	if errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) {
		return nil // the lease is not ours any more: someone else decides now
	}
	return err
}

// adoptFinishRun writes deploy.outcome on recovery.run: closed when the
// adoption was written; busy when somebody else holds the service (or takeover
// cannot be confirmed yet); failed for anything else.
func adoptFinishRun(ctx context.Context, err error) {
	switch {
	case err == nil:
		telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeClosed})
	case errors.Is(err, ErrAdoptBusy), errors.Is(err, ErrRunStillActive), errors.Is(err, ErrLeaseNotExpired),
		errors.Is(err, ErrCannotConfirm), errors.Is(err, ErrTakeoverOwnRun):
		telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeBusy})
	default:
		telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeFailed})
	}
}

// AdoptDriftRequest is the adoption that `deploy --adopt-drift --reason` runs
// before the deploy.
type AdoptDriftRequest struct {
	PK, Service, Stage, Alias string
	Actor, Reason             string
	// RequestHash is the hash of the idempotent request of the deploy ("" = none).
	// A request that already has an operation is a RE-RUN: the drift was adopted by
	// the first run, and adopting again would move the baseline under the deploy.
	RequestHash string
	Owner       store.Owner
}

// AdoptBlockedError is ErrNotAdoptable for a service that a previous deploy
// BLOCKED: it names the operation and why it blocked, so a caller can report it.
type AdoptBlockedError struct {
	Service, Stage, OpID string
	Reason               model.BlockReason
}

// Error implements error.
func (e *AdoptBlockedError) Error() string {
	return fmt.Sprintf("%v: %s/%s is blocked by operation %s: close it first (rollback if it can go back, adopt if not), then deploy",
		ErrNotAdoptable, e.Service, e.Stage, e.OpID)
}

// Is makes errors.Is(err, ErrNotAdoptable) true.
func (e *AdoptBlockedError) Is(target error) bool { return target == ErrNotAdoptable }

// AdoptDriftResult says what happened. Adopted=false is not an error: Reason
// says why the deploy can go on without adopting.
type AdoptDriftResult struct {
	Adopted bool
	Reason  string
	AdoptResult
}

// AdoptDrift is the first half of `deploy --adopt-drift --reason` (SPEC "Deploy
// urgente con drift"): when the service is FREE and AWS differs from the baseline,
// it adopts what AWS has (an ADOPT operation of its own, exactly Adopt) so that the
// deploy that follows starts from it. The generation moves (+1): the package the
// deploy prepares AFTER this reads the new one, so no reauthorization is needed.
// The cost, from the SPEC: if that deploy fails, the rollback returns to the adopted
// state, drift included. Two more costs: the adoption happens BEFORE the package is
// compiled or prepared, so if the build or `prepare` fail afterwards the drift stays
// adopted (irreversibly) with no deploy; and a --adopt-drift with no drift leaves one
// CANCELLED ADOPT operation row and moves leaseEpoch by +1 on every deploy.
//
//   - No reason or no actor: ErrAdoptInput, before anything is read.
//   - A request that already has an operation (a re-run): Adopted=false.
//   - No STATE (not onboarded: the deploy onboards it): Adopted=false.
//   - BLOCKED: ErrNotAdoptable: close that deploy first (rollback, or adopt).
//   - BUSY: ErrAdoptBusy.
//   - AVAILABLE and no drift: Adopted=false, the operation it opened is cancelled
//     and the service given back; nothing moved.
func AdoptDrift(ctx context.Context, d AdoptDeps, req AdoptDriftRequest) (res AdoptDriftResult, err error) {
	in := AdoptInput{PK: req.PK, Service: req.Service, Stage: req.Stage, Alias: req.Alias, Actor: req.Actor, Reason: req.Reason, RequireDrift: true}
	ctx, end := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandAdopt, Service: req.Service, Stage: req.Stage}, "")
	defer telemetry.EndWith(end, &err)()
	defer func() { adoptFinishRun(ctx, err) }()

	if err := validateAdopt(d, in, false); err != nil {
		return AdoptDriftResult{}, err
	}
	if req.Owner.Name == "" {
		return AdoptDriftResult{}, fmt.Errorf("%w: adopt needs the owner of this process (store.NewOwner)", ErrAdoptInput)
	}
	if req.RequestHash != "" {
		r, err := d.Store.ResolveRequest(ctx, req.PK, req.RequestHash)
		if err != nil {
			return AdoptDriftResult{}, fmt.Errorf("adopt: look the request up: %w", err)
		}
		if r.Class != store.RequestNew && r.Class != store.RequestOrphan {
			return AdoptDriftResult{Reason: "the request already has an operation (a re-run): nothing adopted"}, nil
		}
	}
	state, err := d.Store.GetState(ctx, req.PK)
	if errors.Is(err, store.ErrNotFound) {
		return AdoptDriftResult{Reason: "the service has no state yet (the deploy onboards it): nothing to adopt"}, nil
	}
	if err != nil {
		return AdoptDriftResult{}, fmt.Errorf("adopt: read state: %w", err)
	}
	switch state.Availability {
	case model.AvailabilityBlocked:
		blocked := &AdoptBlockedError{Service: req.Service, Stage: req.Stage, OpID: state.ActiveOperationID}
		if op, err := d.Store.GetOp(ctx, req.PK, state.ActiveOperationID); err == nil {
			blocked.Reason = op.BlockReason
		}
		return AdoptDriftResult{}, blocked
	case model.AvailabilityAvailable:
	default:
		return AdoptDriftResult{}, busyError(state)
	}
	r, err := adoptFree(ctx, d, req.Owner, state, in)
	if errors.Is(err, errNoDrift) {
		return AdoptDriftResult{Reason: "AWS matches the baseline: no drift to adopt"}, nil
	}
	if err != nil {
		return AdoptDriftResult{}, err
	}
	return AdoptDriftResult{Adopted: true, AdoptResult: r}, nil
}
