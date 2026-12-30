package recover

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Revert is the `revert` command (DEV-943): it moves the live alias of a service, or of one
// function, back to the versions an earlier generation recorded. It is the way back from a release
// that finished and passed its checks but turns out to be broken: `rollback` cannot do it
// (it needs an open, blocked or stopped deploy and goes back to ITS baseline).
//
// One path with the rest of the recovery layer, nothing is reimplemented:
//
//   - The lease, the fence, the ledger and the takeover are the ones of any operation. The
//     service must be AVAILABLE: revert opens a NEW operation (kind REVERT, FORWARD) in one
//     transaction with the lease, exactly as adopt does for a free service. A service that is BUSY
//     or BLOCKED by something else is refused (ErrRevertBusy, ErrRevertBlocked). The only open
//     operation revert enters is its own: a REVERT that was cut (see below).
//   - The baseline of the target generation is found in S3 by its number (baseline.Finder: the
//     object under baselines/<service>/<stage>/<generation>-) and read with its hash checked.
//   - PREFLIGHT, which changes nothing: every target version of the selected functions must still
//     exist in Lambda with the code hash the snapshot recorded (when it recorded one), and every
//     alias must exist. Any problem ends the operation FAILED (PREFLIGHT_REFUSED: the ledger holds
//     no UPDATE_ALIAS, so no traffic changed) and the error lists every one.
//   - The aliases go DIRECTLY to the target version at 100%, through alias.Controller.RollbackAlias
//     (the move rollback uses for its restore: one UPDATE_ALIAS step per function, in the pool, no
//     gradual shift, no metrics window), then the informative healthcheck of rollback (rollbacker.healthcheck).
//   - The operation closes SUCCEEDED as a NEW generation (+1) whose baseline is the OBSERVED state
//     after the move, never a copy of the old one, so the next deploy sees no drift. With a
//     function selected only that function moves and the rest of the baseline is carried over
//     (model.Snapshot.CarryOver), as for a --function deploy.
//
// Interrupted revert. A revert cut in the middle (process killed, lease expired) leaves its
// operation RUNNING (or BLOCKED) with its lease held by a process that is gone, and the target
// written on the OP row. Running `revert` again resumes it: it takes the lease over (takeover:
// the lease must have expired and GitHub must say the old run ended), continues THAT target (flags
// that name another one are refused), resolves the UPDATE_ALIAS the cut left INTENT/UNKNOWN by
// reading AWS (the same verify rollback uses), skips every alias that is already on its target
// and closes. Nothing moves twice: each move reads the alias first. `resume` is not used: it
// rebuilds the plan of a deploy from its package and release commit, and a revert has neither;
// resume names `revert` when it meets one.
//
// Not reverted (the report and the help say it): the IAM permissions, the triggers, the HTTP API and
// the configuration that lives outside the version of the broken release, data and schema changes,
// and the functions created after the target generation.
func Revert(ctx context.Context, d RevertDeps, in RevertInput) (res RevertResult, err error) {
	if err := in.validate(); err != nil {
		return RevertResult{}, err
	}
	if d.Store == nil || d.Baseline == nil || d.GitHub == nil || d.Clients.Lambda == nil {
		return RevertResult{}, fmt.Errorf("%w: a store, a baseline, GitHub and a Lambda client are required", ErrRevertInput)
	}
	find, ok := d.Baseline.(baseline.Finder)
	if !ok {
		return RevertResult{}, fmt.Errorf("%w: the baseline store cannot find a generation by its number", ErrRevertInput)
	}
	pk := model.PartitionKey(in.Account, in.Region, in.Service, in.Stage)
	info := telemetry.RunInfo{Command: telemetry.CommandRevert, Service: in.Service, Stage: in.Stage, Direction: model.DirectionForward}
	var previous string
	if st, e := d.Store.GetState(ctx, pk); e == nil && st.ActiveOperationID != "" {
		if op, e := d.Store.GetOp(ctx, pk, st.ActiveOperationID); e == nil && op.Kind == model.OpKindRevert {
			previous, info.OpID, info.OpKind, info.BaseGeneration = op.TraceParent, st.ActiveOperationID, op.Kind, op.BaseGeneration
		}
	}
	ctx, end := telemetry.StartRun(ctx, info, previous)
	defer telemetry.EndWith(end, &err)()
	v := &reverter{d: d, in: in, pk: pk, find: find}
	res, err = v.run(ctx)
	if v.rb == nil || !v.rb.finished {
		switch {
		case err == nil:
		case errors.Is(err, ErrRevertBusy):
			telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeBusy})
		default:
			telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeFailed})
		}
	}
	return res, err
}

// reverter is the state of one Revert. rb is the session of the steps it reuses from rollback (the
// kit, the healthcheck, the pending-step resolution, the settled observation and the block); it
// holds no rollback state of its own.
type reverter struct {
	d    RevertDeps
	in   RevertInput
	pk   string
	find baseline.Finder

	state  model.State
	op     model.Op
	opID   string
	target revertTarget
	// function is the function key the revert is limited to ("" = the whole service).
	function string
	plan     []revertFn
	resumed  bool

	lease   *store.Lease
	work    context.Context
	renewal *renewal
	rb      *rollbacker
	// prior is what each alias served when its move read it (the version it moves away from), by function key.
	prior map[string][]string
	res   RevertResult
	mu    sync.Mutex // protects res while the pool runs
}

// revertFn is one function the revert moves: where its alias must end.
type revertFn struct {
	key, name, alias, version string
	codeSHA                   string // "" when the snapshot did not record it
}

func (v *reverter) run(ctx context.Context) (RevertResult, error) {
	var err error
	if v.state, err = v.d.Store.GetState(ctx, v.pk); errors.Is(err, store.ErrNotFound) {
		return v.res, fmt.Errorf("%w: %s/%s has no recorded state: nothing to go back to (deploy it first)", ErrRevertInput, v.in.Service, v.in.Stage)
	} else if err != nil {
		return v.res, fmt.Errorf("recover: read state of %s/%s: %w", v.in.Service, v.in.Stage, err)
	}
	switch v.state.Availability {
	case model.AvailabilityAvailable:
		if err := v.resolveFresh(ctx); err != nil {
			return v.res, err
		}
		if err := v.reserve(ctx); err != nil {
			return v.res, err
		}
	default:
		if err := v.resumeOwn(ctx); err != nil {
			return v.res, err
		}
	}
	return v.runUnderLease(ctx)
}

// --- the target ----------------------------------------------------------------

// resolveFresh reads, without a lease and writing nothing, everything that decides the target of a
// new revert; every refusal here leaves the service exactly as it was.
func (v *reverter) resolveFresh(ctx context.Context) error {
	gen := v.in.ToGeneration
	switch {
	case v.in.ToSHA != "":
		var err error
		if gen, err = v.generationOfSHA(ctx); err != nil {
			return err
		}
	case gen == 0:
		if err := v.refuseSecondRevert(ctx); err != nil {
			return err
		}
		gen = v.state.Generation - 1
	}
	return v.loadTarget(ctx, gen, v.in.Function)
}

// loadTarget reads the baseline of the generation to go back to and the one the service is at,
// and applies the refusals that depend on them.
func (v *reverter) loadTarget(ctx context.Context, gen int64, function string) error {
	cur := v.state.Generation
	switch {
	case gen < 1:
		return fmt.Errorf("%w: %s/%s is at generation %d: there is no earlier generation to go back to", ErrRevertInput, v.in.Service, v.in.Stage, cur)
	case gen == cur:
		return fmt.Errorf("%w: %s/%s is already at generation %d: nothing to revert (to go back further give --to-generation)", ErrRevertInput, v.in.Service, v.in.Stage, cur)
	case gen > cur:
		return fmt.Errorf("%w: generation %d does not exist yet: %s/%s is at %d", ErrRevertInput, gen, v.in.Service, v.in.Stage, cur)
	}
	current, err := v.d.Baseline.Get(ctx, v.in.Service, v.in.Stage, baseline.Ref{URI: v.state.BaselineRef, SHA256: v.state.BaselineSHA256})
	if err != nil {
		return fmt.Errorf("recover: read the baseline of generation %d (the one the service is at): %w", cur, err)
	}
	if current.Generation != cur {
		return fmt.Errorf("%w: STATE is at generation %d but its baseline %s holds generation %d", baseline.ErrIntegrity, cur, v.state.BaselineRef, current.Generation)
	}
	ref, err := v.refOfGeneration(ctx, gen)
	if err != nil {
		return fmt.Errorf("%w: the baseline of generation %d: %w", ErrRevertTarget, gen, err)
	}
	doc, err := v.d.Baseline.Get(ctx, v.in.Service, v.in.Stage, ref)
	if err != nil {
		return fmt.Errorf("%w: the baseline of generation %d: %w", ErrRevertTarget, gen, err)
	}
	if doc.Generation != gen {
		return fmt.Errorf("%w: %s holds generation %d, not %d", baseline.ErrIntegrity, ref.URI, doc.Generation, gen)
	}
	v.target, v.function = revertTarget{Generation: gen, Doc: doc, Current: current}, function
	v.plan = v.buildPlan()
	if function != "" {
		if fs, ok := doc.Snapshot.Functions[function]; !ok || !fs.Exists {
			return fmt.Errorf("%w: function %q did not exist at generation %d (it had: %s)", ErrRevertInput, function, gen, strings.Join(liveKeys(doc.Snapshot), ", "))
		}
	}
	if len(v.plan) == 0 {
		return fmt.Errorf("%w: generation %d recorded no function that existed: there is nothing to move", ErrRevertInput, gen)
	}
	return nil
}

// refOfGeneration locates the baseline of a past generation. The OP row that closed it records the exact key and
// hash of the baseline it wrote (contract-16): no listing of S3. An operation closed before that field existed has
// none, and then the prefix search of baseline.Finder is the fallback (several candidates is an error naming the keys).
func (v *reverter) refOfGeneration(ctx context.Context, gen int64) (baseline.Ref, error) {
	ops, err := v.d.Store.ListOpsClosedAt(ctx, v.pk, gen)
	if err != nil {
		return baseline.Ref{}, fmt.Errorf("recover: read the operation that closed generation %d: %w", gen, err)
	}
	if len(ops) == 1 && ops[0].BaselineRef != "" && ops[0].BaselineSHA256 != "" {
		return baseline.Ref{URI: ops[0].BaselineRef, SHA256: ops[0].BaselineSHA256}, nil
	}
	return v.find.Find(ctx, v.in.Service, v.in.Stage, gen)
}

// refuseSecondRevert: without a target, revert goes to the generation before the current one, and when the current
// generation was closed by a revert that is the BROKEN release's: it would bring it back. It refuses (before any
// lease or write) and names the generation to pass explicitly.
func (v *reverter) refuseSecondRevert(ctx context.Context) error {
	ops, err := v.d.Store.ListOpsClosedAt(ctx, v.pk, v.state.Generation)
	if err != nil {
		return fmt.Errorf("recover: read the operation that closed generation %d: %w", v.state.Generation, err)
	}
	if len(ops) != 1 || ops[0].Kind != model.OpKindRevert {
		return nil
	}
	op := ops[0]
	return &RevertRefusedError{Target: v.state.Generation - 1, Problems: []string{fmt.Sprintf(
		"generation %d was reverted from generation %d (operation %s went back to generation %d); without a target revert would go to generation %d and bring the reverted release back: pass --to-generation %d to go to %d explicitly, or the generation you want",
		v.state.Generation, op.BaseGeneration, opIDOf(op), op.RevertToGeneration, v.state.Generation-1, op.RevertToGeneration, op.RevertToGeneration)}}
}

func liveKeys(s model.Snapshot) []string {
	var out []string
	for k, f := range s.Functions {
		if f.Exists {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// buildPlan lists the functions to move: the ones that existed at the target generation (all of
// them, or the selected one). The version is the one its alias served then; a snapshot that does not
// say it (no alias, or a split) leaves it empty and the preflight refuses it by name.
func (v *reverter) buildPlan() []revertFn {
	var out []revertFn
	for _, key := range sortedKeys(v.target.Doc.Snapshot.Functions) {
		fs := v.target.Doc.Snapshot.Functions[key]
		if !fs.Exists || (v.function != "" && key != v.function) {
			continue
		}
		fn := revertFn{key: key, name: fs.Name, alias: fs.AliasName}
		if len(fs.AliasRouting) == 1 {
			for ver, w := range fs.AliasRouting {
				if w == 1 {
					fn.version = ver
				}
			}
		}
		fn.codeSHA = fs.VersionCodeSHA256[fn.version]
		if fn.codeSHA == "" && fn.version != "" {
			fn.codeSHA = fs.PublishedCodeSHA256 // the alias target's own hash, when the map has none
		}
		out = append(out, fn)
	}
	return out
}

// generationOfSHA is the generation the closed, successful deploy of a commit left the service at.
func (v *reverter) generationOfSHA(ctx context.Context) (int64, error) {
	ops, err := v.d.Store.ListOpsByReleaseSHA(ctx, v.pk, strings.ToLower(v.in.ToSHA))
	if err != nil {
		return 0, fmt.Errorf("recover: look the commit up: %w", err)
	}
	var gens []int64
	var others []string
	for _, op := range ops {
		switch {
		case op.Kind == model.OpKindDeploy && op.Status == model.OpSucceeded && op.ClosedGeneration > 0:
			gens = append(gens, op.ClosedGeneration)
		default:
			others = append(others, fmt.Sprintf("%s %s", opIDOf(op), op.Status))
		}
	}
	slices.Sort(gens)
	switch len(gens) {
	case 1:
		return gens[0], nil
	case 0:
		found := "no operation was created from it"
		if len(others) > 0 {
			slices.Sort(others)
			found = "found only: " + strings.Join(others, ", ")
		}
		return 0, fmt.Errorf("%w: no closed, successful deploy of commit %s in %s/%s (%s); give --to-generation", ErrRevertTarget, v.in.ToSHA, v.in.Service, v.in.Stage, found)
	}
	parts := make([]string, len(gens))
	for i, g := range gens {
		parts[i] = fmt.Sprint(g)
	}
	return 0, fmt.Errorf("%w: commit %s was deployed and closed successfully %d times in %s/%s (generations %s): say which one with --to-generation", ErrRevertTarget, v.in.ToSHA, len(gens), v.in.Service, v.in.Stage, strings.Join(parts, ", "))
}

// --- the lease and the operation ------------------------------------------------

// reserve opens the REVERT operation and takes the lease in ONE transaction (rule 2),
// conditional on the generation that was read: of two simultaneous reservations one wins.
func (v *reverter) reserve(ctx context.Context) (err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanLeaseAcquire)
	defer telemetry.EndWith(end, &err)()
	opID := "op-" + store.NewExecID()[:16]
	w, lease, err := v.d.Store.AcquireWrite(v.state, v.in.Owner, v.state.Generation, opID)
	if err != nil {
		return err
	}
	op := model.Op{
		Key: model.Key{PK: v.pk, SK: model.OpSK(opID)}, Kind: model.OpKindRevert, Status: model.OpRunning, Phase: model.PhaseRestoring,
		Direction: model.DirectionForward, Revision: 1, BaseGeneration: v.state.Generation, TraceParent: telemetry.TraceParent(ctx),
		RevertToGeneration: v.target.Generation, RevertFunction: v.function,
	}
	var info store.WriteInfo
	for range maxResultUnknownRetries {
		if info, err = v.d.Store.TransactInfo(ctx, w, store.Create(op)); !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	annotateDB(ctx, info, err)
	if err != nil {
		if errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) {
			cur, _ := store.CurrentState(err)
			telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseBusy, HolderRunID: cur.LeaseRunID})
			if cur.PK != "" && cur.Availability != model.AvailabilityAvailable {
				return v.notAvailable(ctx, cur)
			}
			return fmt.Errorf("%w: reserving %s: %w", ErrRevertBusy, v.pk, err)
		}
		return fmt.Errorf("recover: reserve the service for the revert: %w", err)
	}
	telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseAcquired, Epoch: lease.Epoch})
	telemetry.UpdateRun(ctx, telemetry.RunInfo{OpID: opID, OpKind: model.OpKindRevert, Direction: model.DirectionForward, LeaseEpoch: lease.Epoch, BaseGeneration: v.state.Generation})
	v.lease, v.opID = lease, opID
	v.op = op
	return nil
}

// notAvailable is the refusal for a service that is not free and whose operation is not a
// revert: BUSY is busy (5), BLOCKED is blocked (2). Nothing was written.
func (v *reverter) notAvailable(ctx context.Context, st model.State) error {
	if st.Availability == model.AvailabilityBlocked {
		e := &RevertBlockedError{OpID: st.ActiveOperationID, Reason: "", Cause: fmt.Errorf("%s/%s is BLOCKED by operation %s: a person closes it first (`draft-deploy rollback` if it can go back, `draft-deploy adopt` if AWS is the state to keep), then revert", v.in.Service, v.in.Stage, statusOr(st.ActiveOperationID, "unknown"))}
		if op, err := v.d.Store.GetOp(ctx, v.pk, st.ActiveOperationID); err == nil {
			e.Reason, e.Step = op.BlockReason, op.BlockedStep
		}
		return e
	}
	return fmt.Errorf("%w: %s/%s is held by operation %s (run %s): revert starts on a free service; wait for it to end", ErrRevertBusy, v.in.Service, v.in.Stage, statusOr(st.ActiveOperationID, "unknown"), statusOr(st.LeaseRunID, "unknown"))
}

// resumeOwn handles a service that is not AVAILABLE: the only operation revert enters is a
// REVERT of its own that was cut (or that blocked). It takes the lease over, reads everything
// again under it and turns the operation RUNNING and the service BUSY again.
func (v *reverter) resumeOwn(ctx context.Context) error {
	op, err := v.readOp(ctx, v.state)
	if err != nil {
		return err
	}
	if op.Kind != model.OpKindRevert || op.Status.IsFinal() {
		return v.notAvailable(ctx, v.state)
	}
	res, err := Takeover(ctx, v.d.Store, v.d.GitHub, TakeoverInput{
		PK: v.pk, Repo: v.in.Repo, Owner: v.in.Owner, PollEvery: v.d.PollEvery, WaitMax: v.d.WaitMax, Sleep: v.d.TakeoverSleep,
	})
	switch {
	case err == nil:
	case errors.Is(err, ErrRunStillActive), errors.Is(err, ErrLeaseNotExpired), errors.Is(err, ErrCannotConfirm),
		errors.Is(err, ErrTakeoverConflict), errors.Is(err, ErrTakeoverOwnRun):
		return fmt.Errorf("%w: %w", ErrRevertBusy, err)
	default:
		return err
	}
	v.lease, v.resumed = res.Lease, true
	telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseAcquired, Epoch: res.Lease.Epoch})
	telemetry.UpdateRun(ctx, telemetry.RunInfo{LeaseEpoch: res.Lease.Epoch, Resumed: true})
	// What was read before the lease may be stale: the old holder could write until the takeover.
	if v.state, err = v.d.Store.GetState(ctx, v.pk); err != nil {
		return fmt.Errorf("recover: read state of %s/%s: %w", v.in.Service, v.in.Stage, err)
	}
	if v.op, err = v.readOp(ctx, v.state); err != nil {
		return err
	}
	if v.op.Kind != model.OpKindRevert || v.op.Status.IsFinal() {
		return fmt.Errorf("%w: operation %s is %s %s now", ErrRevertBusy, v.state.ActiveOperationID, v.op.Kind, v.op.Status)
	}
	v.opID = v.state.ActiveOperationID
	// The target is the one the operation recorded; a target given now must be the same.
	if err := v.sameTarget(ctx); err != nil {
		return err
	}
	return v.loadTarget(ctx, v.op.RevertToGeneration, v.op.RevertFunction)
}

func (v *reverter) readOp(ctx context.Context, st model.State) (model.Op, error) {
	if st.ActiveOperationID == "" {
		return model.Op{}, v.notAvailable(ctx, st)
	}
	op, err := v.d.Store.GetOp(ctx, v.pk, st.ActiveOperationID)
	if errors.Is(err, store.ErrNotFound) {
		return model.Op{}, fmt.Errorf("%w: %s/%s is an onboarding that was interrupted (operation %s has no record); `draft-deploy resume` finishes it", ErrRevertBusy, v.in.Service, v.in.Stage, st.ActiveOperationID)
	}
	if err != nil {
		return model.Op{}, fmt.Errorf("recover: read operation %s: %w", st.ActiveOperationID, err)
	}
	return op, nil
}

// sameTarget refuses a run whose flags name a target other than the one of the cut revert it would
// continue. No flag means "continue".
func (v *reverter) sameTarget(ctx context.Context) error {
	gen, fn := v.op.RevertToGeneration, v.op.RevertFunction
	wrong := func(what string) error {
		return fmt.Errorf("%w: operation %s is an interrupted revert of %s/%s to generation %d%s; %s. Run `revert` again without a target to finish it",
			ErrRevertInput, v.state.ActiveOperationID, v.in.Service, v.in.Stage, gen, scopeText(fn), what)
	}
	if v.in.ToGeneration != 0 && v.in.ToGeneration != gen {
		return wrong(fmt.Sprintf("--to-generation %d names another one", v.in.ToGeneration))
	}
	if v.in.ToSHA != "" {
		if g, err := v.generationOfSHA(ctx); err != nil || g != gen {
			return wrong(fmt.Sprintf("--to-sha %s does not name generation %d", v.in.ToSHA, gen))
		}
	}
	if v.in.Function != "" && v.in.Function != fn {
		return wrong(fmt.Sprintf("--function %s is not its scope", v.in.Function))
	}
	return nil
}

func scopeText(fn string) string {
	if fn == "" {
		return " (the whole service)"
	}
	return " (function " + fn + ")"
}

// enter turns an operation that was cut or blocked back to RUNNING and the service to BUSY in one
// fenced transaction; the block it comes from is cleared: it is no longer waiting for a person.
func (v *reverter) enter() error {
	op, err := v.d.Store.GetOp(v.work, v.pk, v.opID)
	if err != nil {
		return fmt.Errorf("recover: read operation %s: %w", v.opID, err)
	}
	if op.Status.IsFinal() {
		return fmt.Errorf("%w: operation %s is already %s", ErrRevertBusy, v.opID, op.Status)
	}
	w := store.UpdateRow(model.Key{PK: v.pk, SK: model.OpSK(v.opID)}, op.Revision, []store.Change{
		store.Set("status", model.OpRunning), store.Set("phase", model.PhaseRestoring),
		store.Remove("blockReason"), store.Remove("blockedStep"), store.Remove("blockedAt"),
	}, store.Or(store.Eq("status", model.OpPending), store.Eq("status", model.OpRunning), store.Eq("status", model.OpBlocked)))
	stateConds := []store.Cond{
		store.Eq("activeOperationId", v.opID),
		store.Or(store.Eq("availability", model.AvailabilityBusy), store.Eq("availability", model.AvailabilityBlocked)),
	}
	for range maxResultUnknownRetries {
		var info store.WriteInfo
		info, err = v.lease.TransactStateInfo(v.work, []store.Change{store.Set("availability", model.AvailabilityBusy)}, stateConds, w)
		annotateDB(v.work, info, err)
		if !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("recover: continue the revert %s: %w", v.opID, err)
	}
	return nil
}

// --- under the lease ---------------------------------------------------------------

func (v *reverter) runUnderLease(ctx context.Context) (RevertResult, error) {
	var cancel context.CancelCauseFunc
	v.work, cancel = context.WithCancelCause(ctx)
	defer cancel(nil)
	d := v.d.RollbackDeps
	v.renewal = startRenewal(v.work, v.lease, d.sleep, d.Store.NowMillis, cancel, store.RenewEvery, renewRetryEvery)
	defer v.renewal.Stop()
	v.res = RevertResult{OpID: v.opID, FromGeneration: v.state.Generation, ToGeneration: v.target.Generation, Resumed: v.resumed}
	v.rb = &rollbacker{d: d, in: v.in.rollbackInput(), pk: v.pk, state: model.State{ActiveOperationID: v.opID}, lease: v.lease, work: v.work, aliasOf: map[string]string{}}
	if v.resumed {
		if err := v.enter(); err != nil {
			return v.res, v.block(0, err)
		}
	}
	var err error
	if v.rb.kit, err = v.rb.newKit(); err != nil {
		return v.res, v.block(0, err)
	}
	steps, err := v.d.Store.ListSteps(v.work, v.pk, v.opID)
	if err != nil {
		return v.res, v.block(0, fmt.Errorf("recover: read the steps of %s: %w", v.opID, err))
	}
	v.rb.view = readLedger(steps)
	if err := v.rb.view.refusal(v.opID); err != nil {
		return v.res, v.block(0, err)
	}
	if err := v.execute(); err != nil {
		var refused *RevertRefusedError
		if errors.As(err, &refused) {
			return v.res, v.refuse(refused)
		}
		return v.res, v.block(v.rb.failedStep(err), err)
	}
	if err := v.closeOp(); err != nil {
		return v.res, err
	}
	if len(v.res.Unhealthy) > 0 {
		return v.res, &RevertUnhealthyError{OpID: v.opID, Functions: slices.Clone(v.res.Unhealthy)}
	}
	return v.res, nil
}

// block writes the block and converts the rollback error to this command's.
func (v *reverter) block(step int64, cause error) error {
	err := v.rb.blockOrFail(step, cause)
	var rb *RollbackBlockedError
	v.res.BlockReason, v.res.BlockStep = v.rb.res.BlockReason, v.rb.res.BlockStep
	if errors.As(err, &rb) {
		return &RevertBlockedError{OpID: rb.OpID, Reason: rb.Reason, Step: rb.Step, Cause: rb.Cause}
	}
	return err
}

// refuse ends the operation FAILED (PREFLIGHT_REFUSED) when the ledger proves no alias moved, and
// blocks it otherwise (a continuation whose earlier process already moved some: a person decides).
func (v *reverter) refuse(e *RevertRefusedError) error {
	e.OpID, e.Target = v.opID, v.target.Generation
	v.res.Refused = e.Problems
	if len(v.rb.view.moves) > 0 {
		return v.block(0, e)
	}
	op, err := v.d.Store.GetOp(v.work, v.pk, v.opID)
	if err != nil {
		return v.block(0, errors.Join(e, fmt.Errorf("recover: read the operation before ending it FAILED: %w", err)))
	}
	in := store.FailInput{
		PK: v.pk, OpID: v.opID, OpRevision: op.Revision, Fence: v.lease.Fence(), BaseGeneration: op.BaseGeneration,
		FromStatus: op.Status, Reason: model.FailPreflightRefused,
	}
	v.renewal.Stop() // the close releases the lease: a renewal after it would be refused by the fence
	for range maxResultUnknownRetries {
		if err = v.d.Store.CloseFailed(v.work, in); !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	if err != nil {
		return errors.Join(e, fmt.Errorf("recover: could not end the operation FAILED: %w", err))
	}
	v.rb.finish(telemetry.RunResult{Outcome: telemetry.OutcomeFailed})
	return e
}

// execute runs the revert: resolve what a cut left pending, preflight, move, healthcheck.
func (v *reverter) execute() error {
	if err := v.rb.resolvePending(); err != nil {
		return err
	}
	if len(v.rb.view.pending) > 0 { // closed now: read the ledger again, so a move verified NOT applied reads as such
		steps, err := v.d.Store.ListSteps(v.work, v.pk, v.opID)
		if err != nil {
			return fmt.Errorf("recover: read the steps of %s: %w", v.opID, err)
		}
		v.rb.view = readLedger(steps)
	}
	if err := v.preflight(); err != nil {
		return err
	}
	v.addLedgerNotes()
	return v.moveAll()
}

// moveAll moves every alias that is not on its target, in the pool, and runs the informative
// healthcheck of every function (moved by this run or found back) in its own worker.
func (v *reverter) moveAll() error {
	type outcome struct {
		moved     bool
		unhealthy string
		warnings  []string
		err       error
	}
	out := make([]outcome, len(v.plan))
	died := boundedEach(v.in.rollbackInput().concurrency(), len(v.plan), func(i int) {
		fn := v.plan[i]
		o := &out[i]
		if o.moved, o.err = v.moveOne(fn); o.err != nil {
			return
		}
		o.unhealthy, o.warnings, o.err = v.rb.healthcheck(fn.name, fn.alias)
	})
	var errs []error
	for i, o := range out {
		if o.err == nil && died[i] == nil {
			if o.moved {
				v.res.Moved = append(v.res.Moved, v.plan[i].name)
			} else {
				v.res.AlreadyThere = append(v.res.AlreadyThere, v.plan[i].name)
			}
		}
		if o.unhealthy != "" {
			v.res.Unhealthy = append(v.res.Unhealthy, o.unhealthy)
		}
		v.res.Warnings = append(v.res.Warnings, o.warnings...)
		errs = append(errs, o.err, died[i])
	}
	if len(v.res.Moved)+len(v.res.AlreadyThere) > 0 && v.in.SkipHealthcheck {
		v.res.Warnings = append(v.res.Warnings, "the healthcheck was skipped (--skip-healthcheck): the aliases were not invoked")
	}
	return joinInOrder(errs)
}

// moveOne puts the alias of one function on its target version at 100%. It reads the alias first
// and moves nothing when it is already there, so a revert that is run again never moves twice.
func (v *reverter) moveOne(fn revertFn) (moved bool, err error) {
	if err := v.lease.Guard(); err != nil {
		return false, err
	}
	out, err := v.d.Clients.reader().GetAlias(v.work, &lambda.GetAliasInput{FunctionName: aws.String(fn.name), Name: aws.String(fn.alias)})
	if err != nil {
		return false, fmt.Errorf("recover: read the alias of %s: %w", fn.name, err)
	}
	live := aws.ToString(out.FunctionVersion)
	v.notePrior(fn.key, live, out.RoutingConfig)
	var extra []string
	if out.RoutingConfig != nil {
		extra = sortedKeys(out.RoutingConfig.AdditionalVersionWeights)
	}
	if live == fn.version && len(extra) == 0 {
		return false, nil
	}
	if live == fn.version { // the target is the primary and a share still goes elsewhere: move from that one
		live = extra[0]
	}
	if _, err := v.rb.kit.alias.RollbackAlias(v.work, alias.Params{Function: fn.name, Alias: fn.alias, Version: live}, alias.Baseline{BlueVersion: fn.version}); err != nil {
		return false, err
	}
	return true, nil
}

// --- the close ---------------------------------------------------------------------

// closeOp observes AWS after the move, checks that every moved alias serves only its target,
// writes the baseline of generation+1 from that observation (what was not moved carried over from
// the baseline the service was at) and closes through S5's Close, which also releases the lease.
func (v *reverter) closeOp() error {
	targets := make([]observe.Target, len(v.plan))
	selected := make(map[string]bool, len(v.plan))
	for i, fn := range v.plan {
		targets[i], selected[fn.key] = observe.Target{Key: fn.key, Name: fn.name}, true
	}
	final, err := v.rb.observeSettled(targets)
	if err != nil {
		return v.block(0, fmt.Errorf("observing AWS after the revert: %w", err))
	}
	if err := v.checkFinal(final); err != nil {
		return v.block(0, err)
	}
	v.compareOutsideVersion(final)
	final = final.CarryOver(v.target.Current.Snapshot, func(k string) bool { return selected[k] })
	op, err := v.d.Store.GetOp(v.work, v.pk, v.opID)
	if err != nil {
		return v.block(0, fmt.Errorf("recover: read the operation before closing: %w", err))
	}
	next := op.BaseGeneration + 1
	ref, err := v.d.Baseline.Put(v.work, v.in.Service, v.in.Stage, next, final)
	if err != nil {
		return v.block(0, fmt.Errorf("recover: write the baseline of generation %d: %w", next, err))
	}
	v.renewal.Stop() // the close releases the lease: a renewal after it would be refused by the fence
	cin := store.CloseInput{
		PK: v.pk, OpID: v.opID, OpRevision: op.Revision, Fence: v.lease.Fence(), BaseGeneration: op.BaseGeneration,
		Baseline: ref, Direction: model.DirectionForward, ClosedAt: time.Now(),
	}
	if actor := strings.TrimSpace(v.in.Actor); actor != "" {
		cin.OpChanges = append(cin.OpChanges, store.Set("rolledBackBy", actor))
	}
	for range maxResultUnknownRetries {
		if err = v.d.Store.Close(v.work, cin); !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	if err != nil {
		return v.block(0, fmt.Errorf("recover: close the operation: %w", err))
	}
	telemetry.UpdateRun(v.work, telemetry.RunInfo{ClosedGeneration: next})
	v.rb.finish(telemetry.RunResult{Outcome: telemetry.OutcomeSucceeded})
	v.res.Status, v.res.ClosedGeneration = model.OpSucceeded, next
	return nil
}

// checkFinal compares the observation with what the revert did, before it becomes the baseline:
// every moved function exists, has an alias and the RevisionId of its published configuration (a
// baseline without it would read as "no drift" for ever) and its alias serves ONLY the target version.
func (v *reverter) checkFinal(final model.Snapshot) error {
	for _, fn := range v.plan {
		fs := final.Functions[fn.key]
		switch {
		case !fs.Exists:
			return fmt.Errorf("%w: function %q does not exist after the revert", errManual, fn.key)
		case fs.Published.RevisionID == "":
			return fmt.Errorf("%w: function %q: no RevisionId of the published configuration (the baseline would not be comparable)", errManual, fn.key)
		case fs.AliasName == "":
			return fmt.Errorf("%w: function %q: no alias after the revert", errManual, fn.key)
		}
		if w, only := fs.AliasRouting[fn.version]; len(fs.AliasRouting) != 1 || !only || w != 1 {
			// The versions the alias may show while AWS settles: the target, and what the alias served
			// before the move. A read of any other version is refused at once.
			accept := []string{fn.version}
			for _, pv := range v.prior[fn.key] {
				if !slices.Contains(accept, pv) {
					accept = append(accept, pv)
				}
			}
			clk := v.d.clock()
			reads, wait := observe.SettleBounds(fs.ProvisionedConcurrency != nil)
			settled, st, err := observe.SettleAlias(v.work, v.d.Clients.reader(), fs.AliasName, observe.Target{Key: fn.key, Name: fn.name},
				observe.AliasWant{Want: fn.version, Accept: accept, First: fs.AliasRouting}, clk.Sleep, clk.Now, reads, wait)
			if err != nil {
				return err
			}
			if st.Outcome != observe.SettleMatched {
				return fmt.Errorf("%w: the alias of %q does not serve only the target version after the revert: %s",
					errManual, fn.key, st.Describe(fn.name, fs.AliasName, fn.version, fs.AliasRouting))
			}
			final.Functions[fn.key] = settled
		}
	}
	return nil
}

// notePrior records the versions an alias served when its move read it, so that the check after
// the move accepts a read that still shows one of them.
func (v *reverter) notePrior(key, live string, routing *lambdatypes.AliasRoutingConfiguration) {
	served := []string{live}
	if routing != nil {
		served = append(served, sortedKeys(routing.AdditionalVersionWeights)...)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.prior == nil {
		v.prior = map[string][]string{}
	}
	v.prior[key] = append(v.prior[key], served...)
}
