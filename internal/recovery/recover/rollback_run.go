package recover

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Rollback is the `rollback` command (R4): it takes the turn of a stopped or
// blocked deploy and sends the service back to its last good state (the
// baseline of the generation the deploy started from).
//
// What comes back (SPEC, "Qué recupera un rollback"):
//
//   - the alias of every function that moved (the version it served before),
//     each one validated; the fields that travel inside the version come with it;
//   - the fields outside the version the deploy touched: provisioned
//     concurrency, asynchronous invocation and tags go back to the baseline value,
//     one annotated step each; reserved concurrency becomes max(previous, new)
//     (runtime.ReservedRollbackTarget) so a rollback never leaves less capacity;
//   - the stage of the HTTP API (RestoreStage);
//   - the functions the deploy created are deleted (lifecycle.DeleteCreated).
//
// What does not: IAM permissions the deploy added (they stay), a trigger's
// filter or batch size (CH-08.4), $LATEST (it may keep the failed code), a
// function the deploy deleted (irreversible: refused unless
// RollbackInput.AcceptIrreversible), and data or events already processed.
//
// It is one path with G1: the aliases come back through alias.Controller
// (RestoreAfterResolvedMove, the very restore RollbackAfterFailure runs), the
// baseline of the alias is rebuilt from the LEDGER (the FUNCTION row of the
// operation, never recomputed), a step left INTENT or UNKNOWN is resolved with
// X2's verify before anything is decided, and the operation closes ROLLED_BACK
// through S5's Close (generation+1, a baseline observed after the rollback).
//
// It is resumable: a rollback cut at any point leaves its steps in the ledger
// and the operation ROLLING_BACK (or BLOCKED again); running `rollback` again
// takes the turn (takeover, R2), resolves what was left pending and finishes.
// Every step it writes is idempotent against AWS (it reads the current value
// first and skips what is already back).
//
// Refusals that change nothing: no open operation, an operation that is
// final (FAILED says there was no traffic change to revert, contract-12), not a
// deploy, a deploy that deleted functions (without --accept-irreversible), a
// pending step that rollback cannot close (a row of a per-function kind with no
// Step.Function, more than one pending step), and a service held by a live process.
// A step left INTENT/UNKNOWN is resolved by Step.Function: from X2's verify
// (UPDATE_ALIAS, fields, DELETE, RECONCILE_HTTP_API, CREATE_FUNCTION, UPDATE_CODE,
// PUBLISH_VERSION), closed FAILED without reading AWS (PREFLIGHT, VALIDATE_*,
// UPDATE_PUBLISHED_CONFIG, ENSURE_IAM: the last two marked as superseded, with a
// warning), or refused before the lease (SYNC_TRIGGERS: it may have added an
// event source the previous code would receive; the operation stays forward).
//
// Telemetry: deploy with deploy.command=rollback and direction ROLLBACK
// (there is no recovery.rollback span), the step spans of the engine, and the
// `blocked` event when it blocks. No reason, actor or value is attached.
func Rollback(ctx context.Context, d RollbackDeps, in RollbackInput) (res RollbackResult, err error) {
	if err := in.validate(); err != nil {
		return RollbackResult{}, err
	}
	if d.Store == nil || d.Baseline == nil || d.GitHub == nil || d.Clients.Lambda == nil {
		return RollbackResult{}, fmt.Errorf("%w: a store, a baseline, GitHub and a Lambda client are required", ErrRollbackInput)
	}
	pk := model.PartitionKey(in.Account, in.Region, in.Service, in.Stage)
	info := telemetry.RunInfo{Command: telemetry.CommandRollback, Service: in.Service, Stage: in.Stage, Direction: model.DirectionRollback}
	var previous string
	if st, e := d.Store.GetState(ctx, pk); e == nil && st.ActiveOperationID != "" {
		if op, e := d.Store.GetOp(ctx, pk, st.ActiveOperationID); e == nil {
			previous, info.OpID, info.OpKind, info.BaseGeneration = op.TraceParent, st.ActiveOperationID, op.Kind, op.BaseGeneration
		}
	}
	ctx, end := telemetry.StartRun(ctx, info, previous)
	defer telemetry.EndWith(end, &err)()
	r := &rollbacker{d: d, in: in, pk: pk, aliasOf: map[string]string{}}
	res, err = r.run(ctx)
	if !r.finished {
		switch {
		case err == nil:
		case errors.Is(err, ErrRollbackBusy):
			telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeBusy})
		default:
			telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeFailed})
		}
	}
	return res, err
}

// rollbacker is the state of one Rollback.
type rollbacker struct {
	d        RollbackDeps
	in       RollbackInput
	pk       string
	finished bool // deploy already has its outcome

	state model.State
	op    model.Op
	view  ledgerView
	doc   baseline.Doc
	// full is the baseline as STATE has it when the operation touched only some of its
	// functions (a --function deploy): doc holds only those, full the rest to carry over.
	full   *model.Snapshot
	inRows map[string]bool
	// keys maps a function NAME of the baseline to its key.
	keys map[string]string

	lease   *store.Lease
	work    context.Context
	renewal *renewal
	kit     *rollbackKit
	// triggersUndone are the functions whose event source mappings this run undid.
	triggersUndone map[string]bool
	res            RollbackResult
	aliasOf        map[string]string // function name -> its alias
	mu             sync.Mutex        // protects res.Warnings while workers run
}

func (r *rollbacker) run(ctx context.Context) (RollbackResult, error) {
	if err := r.prepare(ctx); err != nil {
		return RollbackResult{}, err
	}
	if err := r.takeLease(ctx); err != nil {
		return RollbackResult{}, err
	}
	var cancel context.CancelCauseFunc
	r.work, cancel = context.WithCancelCause(ctx)
	defer cancel(nil)
	r.renewal = startRenewal(r.work, r.lease, r.d.sleep, r.d.Store.NowMillis, cancel, store.RenewEvery, renewRetryEvery)
	defer r.renewal.Stop()
	// What prepare read may be stale: the previous holder could have written until the
	// takeover. Read it all again under the lease, with every refusal.
	if err := r.load(r.work); err != nil {
		return r.res, err
	}
	r.res.OpID = r.state.ActiveOperationID
	r.res.Resumed = r.op.Direction == model.DirectionRollback

	if err := r.enter(); err != nil {
		return r.res, r.blockOrFail(0, err)
	}
	var err error
	if r.kit, err = r.newKit(); err != nil {
		return r.res, r.blockOrFail(0, err)
	}
	if err := r.execute(); err != nil {
		return r.res, r.blockOrFail(r.failedStep(err), err)
	}
	if err := r.closeOp(); err != nil {
		return r.res, err
	}
	if len(r.res.Unhealthy) > 0 {
		return r.res, &UnhealthyError{OpID: r.res.OpID, Functions: slices.Clone(r.res.Unhealthy)}
	}
	return r.res, nil
}

// prepare reads what decides, before the lease is taken: nothing here writes, so
// every refusal leaves the service exactly as it was. It runs AGAIN right after the lease is
// taken (load), so that what is acted on was read under the lease and not before it.
func (r *rollbacker) prepare(ctx context.Context) error { return r.load(ctx) }

// load reads STATE, the operation, the ledger and the baseline and applies every refusal.
func (r *rollbacker) load(ctx context.Context) error {
	var err error
	r.state, err = r.d.Store.GetState(ctx, r.pk)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %s/%s has no recorded state", ErrNothingToRollback, r.in.Service, r.in.Stage)
	}
	if err != nil {
		return fmt.Errorf("recover: read state of %s/%s: %w", r.in.Service, r.in.Stage, err)
	}
	opID := r.state.ActiveOperationID
	if opID == "" {
		return fmt.Errorf("%w: %s/%s has no open operation", ErrNothingToRollback, r.in.Service, r.in.Stage)
	}
	if r.op, err = r.d.Store.GetOp(ctx, r.pk, opID); errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %s/%s is an onboarding that was interrupted (operation %s has no record); `draft-deploy resume` finishes it", ErrNothingToRollback, r.in.Service, r.in.Stage, opID)
	} else if err != nil {
		return fmt.Errorf("recover: read operation %s: %w", opID, err)
	}
	switch {
	case r.op.Status.IsFinal():
		return &FinalOpError{OpID: opID, Status: r.op.Status}
	case r.op.Kind != model.OpKindDeploy:
		return fmt.Errorf("%w: operation %s is a %s", ErrRollbackNotDeploy, opID, r.op.Kind)
	case r.state.Generation != r.op.BaseGeneration:
		return fmt.Errorf("%w: operation %s started from generation %d but the service is at %d; the last good state it would go back to is no longer the current one: use adopt", ErrRollbackStale, opID, r.op.BaseGeneration, r.state.Generation)
	}
	steps, err := r.d.Store.ListSteps(ctx, r.pk, opID)
	if err != nil {
		return fmt.Errorf("recover: read the steps of %s: %w", opID, err)
	}
	r.view = readLedger(steps)
	if err := r.view.refusal(opID); err != nil {
		return err
	}
	if len(r.view.deleted) > 0 && !r.in.AcceptIrreversible {
		return &IrreversibleError{OpID: opID, Functions: slices.Clone(r.view.deleted)}
	}
	if r.doc, err = r.d.Baseline.Get(ctx, r.in.Service, r.in.Stage, baseline.Ref{URI: r.state.BaselineRef, SHA256: r.state.BaselineSHA256}); err != nil {
		return fmt.Errorf("recover: read the baseline of generation %d (where the rollback goes back to): %w", r.op.BaseGeneration, err)
	}
	// The Ref of STATE is the last good state: a valid baseline of another generation would be
	// restored without anybody noticing (S3 integrity only proves the bytes are the ones named).
	if r.doc.Generation != r.state.Generation {
		return fmt.Errorf("%w: STATE is at generation %d but its baseline %s holds generation %d", baseline.ErrIntegrity, r.state.Generation, r.state.BaselineRef, r.doc.Generation)
	}
	// A --function deploy classified (FUNCTION row) only its function: the rollback restores,
	// observes and checks only those, and carries the rest of the baseline over at the close.
	rows, err := r.d.Store.ListFunctions(ctx, r.pk, opID)
	if err != nil {
		return fmt.Errorf("recover: read the FUNCTION rows of %s: %w", opID, err)
	}
	if len(rows) > 0 {
		r.inRows = make(map[string]bool, len(rows))
		for _, row := range rows {
			r.inRows[strings.TrimPrefix(row.SK, model.FunctionPrefix(opID))] = true
		}
		if narrowed := r.doc.Snapshot.Only(func(k string) bool { return r.inRows[k] }); len(narrowed.Functions) < len(r.doc.Snapshot.Functions) {
			full := r.doc.Snapshot
			r.full, r.doc.Snapshot = &full, narrowed
		}
	}
	r.keys = map[string]string{}
	for k, fs := range r.doc.Snapshot.Functions {
		if fs.Name != "" {
			r.keys[fs.Name] = k
		}
	}
	return nil
}

// takeLease takes the turn through takeover (R2): the previous holder must be
// expired and GitHub must confirm that its run ended.
func (r *rollbacker) takeLease(ctx context.Context) error {
	res, err := Takeover(ctx, r.d.Store, r.d.GitHub, TakeoverInput{
		PK: r.pk, Repo: r.in.Repo, Owner: r.in.Owner, PollEvery: r.d.PollEvery, WaitMax: r.d.WaitMax, Sleep: r.d.TakeoverSleep,
	})
	switch {
	case err == nil:
	case errors.Is(err, ErrRunStillActive), errors.Is(err, ErrLeaseNotExpired), errors.Is(err, ErrCannotConfirm),
		errors.Is(err, ErrTakeoverConflict), errors.Is(err, ErrTakeoverOwnRun):
		return fmt.Errorf("%w: %w", ErrRollbackBusy, err)
	default:
		return err
	}
	r.lease = res.Lease
	telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseAcquired, Epoch: res.Lease.Epoch})
	telemetry.UpdateRun(ctx, telemetry.RunInfo{LeaseEpoch: res.Lease.Epoch, Resumed: r.op.Direction == model.DirectionRollback})
	return nil
}

// enter turns the operation to ROLLING_BACK/ROLLBACK and the service to BUSY in
// one fenced transaction. ROLLBACK is for ever (a re-run can never apply the
// package again). The block it comes from is cleared: the operation is no longer
// waiting for a person.
func (r *rollbacker) enter() error {
	op, err := r.d.Store.GetOp(r.work, r.pk, r.state.ActiveOperationID)
	if err != nil {
		return fmt.Errorf("recover: read operation %s: %w", r.state.ActiveOperationID, err)
	}
	if op.Status.IsFinal() {
		return &FinalOpError{OpID: op.SK, Status: op.Status}
	}
	w := store.UpdateRow(model.Key{PK: r.pk, SK: model.OpSK(r.state.ActiveOperationID)}, op.Revision, []store.Change{
		store.Set("status", model.OpRollingBack),
		store.Set("phase", model.PhaseRestoring),
		store.Set("direction", model.DirectionRollback),
		store.Remove("blockReason"), store.Remove("blockedStep"), store.Remove("blockedAt"),
	}, store.Or(store.Eq("status", model.OpPending), store.Eq("status", model.OpRunning), store.Eq("status", model.OpBlocked), store.Eq("status", model.OpRollingBack)))
	stateConds := []store.Cond{
		store.Eq("activeOperationId", r.state.ActiveOperationID),
		store.Or(store.Eq("availability", model.AvailabilityBusy), store.Eq("availability", model.AvailabilityBlocked)),
	}
	for range maxResultUnknownRetries {
		var info store.WriteInfo
		info, err = r.lease.TransactStateInfo(r.work, []store.Change{store.Set("availability", model.AvailabilityBusy)}, stateConds, w)
		annotateDB(r.work, info, err)
		if !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("recover: start the rollback of %s: %w", r.state.ActiveOperationID, err)
	}
	telemetry.UpdateRun(r.work, telemetry.RunInfo{Direction: model.DirectionRollback})
	return nil
}

// maxResultUnknownRetries bounds the re-sends of a write whose answer was lost
// (rule 4 of S1: sending the same write again is safe).
const maxResultUnknownRetries = 3

// blockOrFail writes the block (OP and STATE BLOCKED, with a reason and the step)
// under the lease and returns *RollbackBlockedError. If the lease is gone the
// write is refused by the fence: the original error comes back with the reason.
func (r *rollbacker) blockOrFail(step int64, cause error) error {
	reason := rollbackBlockReason(cause)
	bctx, cancel := context.WithTimeout(context.WithoutCancel(r.work), 30*time.Second)
	defer cancel()
	if err := Block(bctx, r.d.Store, r.lease, BlockInput{OpID: r.state.ActiveOperationID, Reason: reason, Step: step}); err != nil {
		r.finish(telemetry.RunResult{Outcome: telemetry.OutcomeFailed, BlockReason: reason, BlockStep: step})
		r.res.BlockReason, r.res.BlockStep = reason, step
		return errors.Join(cause, fmt.Errorf("recover: could not write the block (%s): %w", reason, err))
	}
	telemetry.Event(r.work, telemetry.EventBlocked)
	r.finish(telemetry.RunResult{Outcome: telemetry.OutcomeBlocked, BlockReason: reason, BlockStep: step})
	r.res.BlockReason, r.res.BlockStep = reason, step
	return &RollbackBlockedError{OpID: r.state.ActiveOperationID, Reason: reason, Step: step, Cause: cause}
}

func (r *rollbacker) finish(res telemetry.RunResult) {
	r.finished = true
	telemetry.FinishRun(r.work, res)
}

// failedStep is the number of the ledger step to blame: the one the engine names,
// or else the last step that is not CONFIRMED. 0 when none.
func (r *rollbacker) failedStep(err error) int64 {
	var sf *engine.StepFailedError
	var un *engine.UnknownError
	var pc *engine.PreviousNotConfirmedError
	switch {
	case errors.As(err, &sf):
		return sf.Seq
	case errors.As(err, &un):
		return un.Seq
	case errors.As(err, &pc):
		return pc.Seq
	}
	if r.kit != nil {
		if last, ok := r.kit.eng.Last(); ok && last.Status != model.StepConfirmed {
			return stepNumber(last)
		}
	}
	return 0
}

// warn records something rollback does not undo.
func (r *rollbacker) warn(format string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.res.Warnings = append(r.res.Warnings, fmt.Sprintf(format, a...))
}

func sortedKeys[M ~map[string]V, V any](m M) []string { return slices.Sorted(maps.Keys(m)) }

func joinNames(n []string) string { return strings.Join(n, ", ") }
