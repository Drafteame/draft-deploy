package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Result is how one execution of a plan ended. It never carries an environment
// value: the OP, the reason and counters only.
type Result struct {
	OpID string
	// Status is the status the OP has after this run: SUCCEEDED when it closed,
	// BLOCKED when it blocked. When the block could not be written (the lease was
	// lost) it is the last status this run wrote (RUNNING).
	Status      model.OpStatus
	BlockReason model.BlockReason
	// BlockStep is the ledger step number that blocked the operation (0: none).
	BlockStep        int64
	ClosedGeneration int64
	// Warnings are things the operator should know that did not stop the deploy
	// (a trigger cleanup that was skipped, a function rolled out without a
	// healthcheck). Names only, no values.
	Warnings []string
}

// Workaround is the way out the operator is told when a plan needs a validation
// that cannot be made (see docs/recovery/validation-without-rollout.md). It names
// no function and no value.
const Workaround = "Deploy this service without --state-table and --package-bucket (the classic path), " +
	"or add a code or configuration change that can be validated (a function that rolls out with a healthcheck)."

// blockTimeout bounds the write of a block: the work context may already be
// canceled (that is often why we are blocking), so the write gets its own.
const blockTimeout = 30 * time.Second

// Execute runs the plan of a session that Run left in DispositionProceed (G1-B):
// the steps in order through the Kit, the validation, X9, the close (S5) and the
// release of the lease. It does not call Finish: the caller does, after reading
// the Result.
//
// A step that fails writes the block (recover.Block, with the reason mapped by
// blockReasonOf and the number of the doubtful ledger step) and returns
// *BlockedError. If the block cannot be written (the lease is lost, the write
// keeps failing) the OP stays as it is and the lease expires, R2 takes the turn;
// the error then wraps the cause and the write error and Result.Status is RUNNING.
func (s *Session) Execute() (*Result, error) {
	if s == nil || s.Disposition != DispositionProceed || s.Plan == nil || s.Kit == nil || s.Lease == nil || s.r == nil {
		return nil, fmt.Errorf("%w: only a session that Run left in DispositionProceed can be executed", ErrInvalidInput)
	}
	return newExecutor(s).execute()
}

func newExecutor(s *Session) *executor {
	x := &executor{
		s: s, r: s.r, kit: s.Kit, plan: s.Plan, ctx: s.Ctx, opID: s.r.opID,
		baselines: map[string]alias.Baseline{}, versions: map[string]string{}, attempted: map[string]bool{}, restored: map[string]bool{}, lastMove: map[string]alias.Move{},
		keyOfName: map[string]string{}, opRev: s.Op.Revision, status: s.Op.Status, phase: s.Op.Phase,
	}
	for _, f := range s.Plan.Functions {
		x.keyOfName[f.Name] = f.Key
	}
	return x
}

// executor carries the state of one Execute. Steps run one at a time.
type executor struct {
	s    *Session
	r    *runner
	kit  *Kit
	plan *Plan
	ctx  context.Context
	opID string

	// baselines are X6's Baseline of every function that rolls out, computed ONCE
	// before the first change and never again: after the alias moved a new one
	// would say BlueVersion=green or ErrSplitTraffic. Held for the whole run; the
	// ledger keeps the origin of every move (RollbackAlias falls back to it).
	baselines map[string]alias.Baseline
	// versions are the versions this run published, by function key.
	versions  map[string]string
	attempted map[string]bool // the alias of the function was asked to move
	// restored are the functions whose previous version was put back (and validated)
	// after a failure.
	restored     map[string]bool
	lastMove     map[string]alias.Move // the move being attempted, by function key
	justRestored string                // the function restored by the step that is failing
	keyOfName    map[string]string

	opRev           int64
	status          model.OpStatus
	phase           model.Phase
	validatedPassed bool
	warnings        []string
}

func (x *executor) execute() (*Result, error) {
	if err := x.start(); err != nil {
		return x.fail(err)
	}
	for _, ps := range x.plan.Steps {
		if err := x.ctx.Err(); err != nil {
			return x.fail(err)
		}
		if err := x.enterPhase(ps.Kind); err != nil {
			return x.fail(err)
		}
		if err := x.step(ps); err != nil {
			return x.failStep(err)
		}
	}
	return x.finish()
}

// start checks what can be checked before any change, reads the Baseline of
// every function that will roll out, and moves the OP to RUNNING.
func (x *executor) start() error {
	if err := x.checkPlan(); err != nil {
		return err
	}
	for _, ps := range x.plan.Steps {
		if ps.Spec.Alias == nil {
			continue
		}
		if _, done := x.baselines[ps.Function]; done {
			continue
		}
		if x.kit.Alias == nil {
			return &MissingClientError{Kind: ps.Kind, Client: "Lambda invoker and CloudWatch"}
		}
		b, err := x.kit.Alias.Baseline(x.ctx, *ps.Spec.Alias)
		if err != nil {
			return err
		}
		x.baselines[ps.Function] = b
	}
	// Persist every Baseline BEFORE the first alias of any function moves, so a crash
	// after a move leaves what R3 and R4 need (CONTRACTS, contract-11).
	if err := x.persistBaselines(); err != nil {
		return err
	}
	return x.writeOp(model.OpRunning, x.firstPhase())
}

// checkPlan refuses, before any effect, a plan that X5 or X8 would stop half way.
func (x *executor) checkPlan() error {
	if !x.hasKind(model.StepDeleteFunction) {
		return nil
	}
	if len(x.validationSet()) == 0 {
		return &UnsupportedPlanError{Reason: "the plan deletes functions and no remaining function can be validated with a passed healthcheck first " +
			"(X5 deletes only after one, and a healthcheck is never synthesized). " + Workaround}
	}
	return nil
}

func (x *executor) hasKind(k model.StepKind) bool {
	return slices.ContainsFunc(x.plan.Steps, func(s PlanStep) bool { return s.Kind == k })
}

// needsValidation says that a later step (a delete, the removal of stale
// triggers) needs a VALIDATE_SERVICE with a passed healthcheck behind it.
func (x *executor) needsValidation() bool {
	return x.hasKind(model.StepDeleteFunction) || slices.ContainsFunc(x.plan.Steps, func(s PlanStep) bool { return s.Spec.RemoveStale })
}

// validationSet is what the VALIDATE_SERVICE step validates, by function key.
//
//   - Functions that rolled out in this plan (L2's global VALIDATE_SERVICE is the
//     aggregate of their validations: X6 validates one function per call).
//   - When something later needs a PASSED healthcheck (a delete, the removal of
//     stale triggers) a function without a healthcheck is left out: X6 would record
//     {"healthcheck":"skipped"} and X5/X8 refuse to go on after such a row.
//   - When nothing rolled out but something needs the validation (a delete-only
//     plan), the functions that remain are validated with a real healthcheck of
//     their alias. Nobody synthesizes a passed result.
//   - Nothing rolled out and nothing needs it: the set is empty and the step does
//     not run (no row).
func (x *executor) validationSet() []keyedParams {
	var rolled []keyedParams
	for _, ps := range x.plan.Steps {
		if ps.Kind != model.StepValidateService {
			continue
		}
		for _, p := range ps.Spec.ValidateService {
			rolled = append(rolled, keyedParams{key: x.keyOfName[p.Function], p: p})
		}
	}
	need := x.needsValidation()
	pick := func(in []keyedParams) []keyedParams {
		if !need {
			return in
		}
		return slices.DeleteFunc(slices.Clone(in), func(k keyedParams) bool { return !k.p.Health.Enabled })
	}
	if out := pick(rolled); len(out) > 0 || !need {
		return out
	}
	var survivors []keyedParams
	for _, f := range x.plan.Functions {
		if f.Class == model.ClassDelete {
			continue
		}
		fs, ok := x.s.Observed.Functions[f.Key]
		if !ok || !fs.Exists {
			continue
		}
		if f.Class == model.ClassCreate {
			continue // validated as part of its own rollout, never a survivor
		}
		survivors = append(survivors, keyedParams{key: f.Key, p: alias.Params{
			Function: f.Name, Alias: x.r.in.Alias, Strategy: x.r.in.Strategy, Health: x.r.in.healthFor(f.Key),
		}})
	}
	return pick(survivors)
}

type keyedParams struct {
	key string
	p   alias.Params
}

// firstPhase is the phase of the first step that has one (OBSERVING otherwise).
func (x *executor) firstPhase() model.Phase {
	for _, ps := range x.plan.Steps {
		if p := phaseOf(ps.Kind); p != "" {
			return p
		}
	}
	return model.PhaseObserving
}

func phaseOf(k model.StepKind) model.Phase {
	switch k {
	case model.StepCreateFunction, model.StepUpdateCode:
		return model.PhaseUpdatingCode
	case model.StepUpdatePublishedConfig:
		return model.PhaseUpdatingPublishedConfig
	case model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage:
		return model.PhaseRollingOut
	case model.StepValidateService:
		return model.PhaseValidatingService
	}
	return ""
}

func (x *executor) enterPhase(k model.StepKind) error {
	p := phaseOf(k)
	if p == "" || p == x.phase {
		return nil
	}
	return x.writeOp(model.OpRunning, p)
}

// writeOp writes status and phase of the OP under the lease fence. The write is
// conditional on the revision this run holds, so another writer is refused.
func (x *executor) writeOp(status model.OpStatus, phase model.Phase) error {
	return x.writeOpDir(status, phase, model.DirectionForward)
}

// writeOpDir is writeOp that can also turn the operation to ROLLBACK (for ever: the
// condition is that it is still FORWARD).
func (x *executor) writeOpDir(status model.OpStatus, phase model.Phase, dir model.Direction) error {
	changes := []store.Change{store.Set("status", status), store.Set("phase", phase)}
	if dir != model.DirectionForward {
		changes = append(changes, store.Set("direction", dir))
	}
	w := store.UpdateRow(model.Key{PK: x.s.PK, SK: model.OpSK(x.opID)}, x.opRev, changes,
		store.Eq("direction", model.DirectionForward))
	var err error
	for range maxUnknownRetries { // rule 4: a lost answer is resolved by sending the same write again
		if _, err = x.s.Lease.TransactInfo(x.ctx, w); !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("run: write the operation phase: %w", err)
	}
	x.opRev++
	x.status, x.phase = status, phase
	return nil
}

// step runs one planned step through the Kit.
func (x *executor) step(ps PlanStep) error {
	sp, k := ps.Spec, x.kit
	switch ps.Kind {
	case model.StepEnsureIAM:
		if k.IAM == nil {
			return &MissingClientError{Kind: ps.Kind, Client: "IAM"}
		}
		_, err := k.IAM.EnsureIAM(x.ctx, *sp.IAM)
		return err
	case model.StepCreateFunction:
		if _, err := k.Lifecycle.CreateFunction(x.ctx, *sp.Create); err != nil {
			return err
		}
		// A new function has no RevisionId in the Kit: the next mutation (X7) needs it.
		_, err := k.Revisions.Observe(x.ctx, sp.Create.Name)
		return err
	case model.StepUpdateCode:
		_, err := k.Revisions.UpdateCode(x.ctx, *sp.Code)
		return err
	case model.StepUpdatePublishedConfig:
		_, err := k.Revisions.UpdateSettings(x.ctx, *sp.Settings)
		return err
	case model.StepUpdateUnpublishedField:
		return x.runtimeField(ps)
	case model.StepPublishVersion:
		res, err := k.Revisions.Publish(x.ctx, *sp.Publish)
		if err != nil {
			return err
		}
		if res.Version == "" {
			return fmt.Errorf("%w: the publish of %q did not say which version it made", ErrInvalidPlanOrder, ps.Function)
		}
		x.versions[ps.Function] = res.Version
		return nil
	case model.StepPreflight:
		return x.preflight(ps)
	case model.StepUpdateAlias:
		return x.updateAlias(ps)
	case model.StepValidateStage:
		return x.validateStage(ps)
	case model.StepReconcileHTTPAPI:
		if k.HTTPAPI == nil {
			return &MissingClientError{Kind: ps.Kind, Client: "HTTP API"}
		}
		_, err := k.HTTPAPI.Reconcile(x.ctx, *sp.HTTPAPI)
		return err
	case model.StepSyncTriggers:
		return x.syncTriggers(ps)
	case model.StepValidateService:
		return x.validateService()
	case model.StepDeleteFunction:
		_, err := k.Lifecycle.DeleteFunction(x.ctx, *sp.Delete)
		return err
	}
	return fmt.Errorf("%w: unknown planned step kind %q", ErrInvalidInput, ps.Kind)
}

// runtimeField runs the engine specs of an out-of-version field (reserved and
// provisioned concurrency, async invoke, tags). Those calls carry no RevisionId
// and may move the RevisionId of the function (T0 measures which ones do), so the
// Kit re-reads it afterwards: the next X7 mutation would otherwise get a 412 from
// our own change. The re-read can adopt the revision of someone else who changed
// the function in that instant (the residual window X7 documents).
func (x *executor) runtimeField(ps PlanStep) error {
	for _, spec := range ps.Spec.Runtime {
		if _, err := x.kit.Engine.Run(x.ctx, spec); err != nil {
			return x.rollbackField(ps.Function, err)
		}
	}
	if name := x.nameOf(ps.Function); name != "" {
		if _, err := x.kit.Revisions.Observe(x.ctx, name); err != nil {
			return fmt.Errorf("run: re-read the revision of %q after %s: %w", ps.Function, ps.Field, err)
		}
	}
	return nil
}

// rollbackField is the rollback of a runtime field that failed AFTER the alias of its
// function moved (provisioned concurrency that does not become READY, async
// invoke on the new alias): as the default deploy does, the previous version is
// restored (bluegreen.go rolls the alias back when applyProvisionedConcurrency
// fails). A function whose alias did not move is left as it is.
func (x *executor) rollbackField(key string, cause error) error {
	if !x.attempted[key] {
		return cause
	}
	for _, ps := range x.plan.Steps {
		if ps.Kind == model.StepUpdateAlias && ps.Function == key {
			p, b, err := x.params(ps)
			if err != nil {
				return errors.Join(cause, err)
			}
			return x.rollbackIfMoved(key, p, b, cause)
		}
	}
	return cause
}

func (x *executor) nameOf(key string) string {
	for _, f := range x.plan.Functions {
		if f.Key == key {
			return f.Name
		}
	}
	return ""
}

// params is the Params of a function with the version this run published (the
// version the alias serves, for a function that only changes runtime fields).
func (x *executor) params(ps PlanStep) (alias.Params, alias.Baseline, error) {
	p := *ps.Spec.Alias
	b := x.baselines[ps.Function]
	p.Version = x.versions[ps.Function]
	if p.Version == "" && ps.Kind == model.StepValidateStage {
		p.Version = b.BlueVersion
	}
	if p.Version == "" {
		return p, b, fmt.Errorf("%w: step %d (%s of %q) came before the version it needs exists", ErrInvalidPlanOrder, ps.Index, ps.Kind, ps.Function)
	}
	return p, b, nil
}

func (x *executor) preflight(ps PlanStep) error {
	p, b, err := x.params(ps)
	if err != nil {
		return err
	}
	if !p.Health.Enabled {
		return nil // X6 runs no PREFLIGHT without a healthcheck (Move.NoHealthcheck is the other half)
	}
	return x.kit.Alias.Preflight(x.ctx, p, b)
}

// updateAlias is the UPDATE_ALIAS of L2: every move of the rollout, with the
// stage validation between the intermediate ones, exactly the sequence of
// alias.Controller.Rollout (a new alias moves straight to 100%).
func (x *executor) updateAlias(ps PlanStep) error {
	p, b, err := x.params(ps)
	if err != nil {
		return err
	}
	cfg := x.r.in.rolloutPolicy()
	forward := func(percent int, from string) alias.Move {
		m := alias.Move{Function: p.Function, Alias: p.Alias, Version: p.Version, GreenPercent: percent, From: from, NoHealthcheck: !p.Health.Enabled}
		if percent < 100 {
			m.Blue = from
		}
		return m
	}
	move := func(percent int) error {
		x.attempted[ps.Function] = true
		m := forward(percent, b.BlueVersion)
		x.lastMove[ps.Function] = m
		_, merr := x.kit.Alias.MoveAlias(x.ctx, m)
		return merr
	}
	switch {
	case b.BlueVersion == "": // a new alias: nothing to roll back to
		x.attempted[ps.Function] = true
		_, err = x.kit.Alias.MoveAlias(x.ctx, forward(100, ""))
		return err
	case p.Strategy == deployer.RolloutStrategyDirect:
		return x.rollbackIfMoved(ps.Function, p, b, move(100))
	}
	for _, percent := range cfg.Steps {
		if percent == 100 {
			break
		}
		if err := move(percent); err != nil {
			return x.rollbackIfMoved(ps.Function, p, b, err)
		}
		if err := x.kit.Alias.ValidateStage(x.ctx, p, b, cfg.Interval); err != nil {
			return x.rollbackIfMoved(ps.Function, p, b, err)
		}
	}
	return x.rollbackIfMoved(ps.Function, p, b, move(100))
}

// validateStage is the VALIDATE_STAGE of L2: the bake after the alias is at 100%.
func (x *executor) validateStage(ps PlanStep) error {
	p, b, err := x.params(ps)
	if err != nil {
		return err
	}
	if p.Strategy == deployer.RolloutStrategyDirect {
		// X6 runs no stage validation for a direct flip (Controller.Rollout does
		// Preflight, the move and ValidateService): there is no baseline traffic to
		// compare with. The field that needs a wait (provisioned concurrency) waits in
		// its own step until READY.
		return nil
	}
	return x.rollbackIfMoved(ps.Function, p, b, x.kit.Alias.ValidateStage(x.ctx, p, b, x.r.in.rolloutPolicy().Bake))
}

// rollbackIfMoved is the rollback of alias.Controller.Rollout, the SAME code
// (Controller.RollbackAfterFailure): when a step FAILED after the alias was asked
// to move, restore the previous version with the only step allowed after a FAILED
// one and validate the service. A step left INTENT or UNKNOWN is not rolled back
// (resume resolves it). What is G1-B's own: a new alias (no BlueVersion) has
// nothing to restore, and "asked to move" is tracked per function in x.attempted.
// It returns cause, joined with the rollback's own error if that failed too. The
// operation blocks either way: restoring the alias does not undo the code, the
// configuration or the other functions, so a person decides (rollback, resume or
// adopt).
func (x *executor) rollbackIfMoved(key string, p alias.Params, b alias.Baseline, cause error) error {
	if cause == nil {
		return nil
	}
	if b.BlueVersion == "" {
		return cause
	}
	// The cause travels in a box so that "the rollback and its validation went
	// through" is a pointer comparison (errors of any type are not always comparable).
	box := &causeBox{err: cause}
	var rolledBack bool
	var err error
	switch outcome, rerr := x.resolvePendingMove(key); outcome {
	case moveConfirmed:
		// A move left INTENT/UNKNOWN that AWS shows applied: it is CONFIRMED now, and
		// the restore is the same one RollbackAfterFailure does.
		rolledBack, err = x.kit.Alias.RestoreAfterResolvedMove(x.ctx, p, b, box)
	case moveNotApplied:
		// The step is FAILED (verified not applied): nothing moved, nothing to restore.
		// The error is the verified one, not the lost answer, so it blocks as a failed
		// check and not as an unknown result.
		return fmt.Errorf("the alias move was verified not applied: %w", rerr)
	case moveIndeterminate:
		return errors.Join(cause, rerr)
	default:
		rolledBack, err = x.kit.Alias.RollbackAfterFailure(x.ctx, p, b, x.attempted[key], box)
	}
	if rolledBack && err == error(box) {
		x.restored[key], x.justRestored = true, key
		return cause
	}
	if err == error(box) {
		return cause
	}
	return err
}

type moveOutcome int

const (
	moveNothingPending moveOutcome = iota // the last step is not a pending UPDATE_ALIAS
	moveConfirmed
	moveNotApplied
	moveIndeterminate
)

// resolvePendingMove reads AWS (X2's alias Verify, with the lease Guard, the double
// photo and the settle wait) when the last step of the ledger is an UPDATE_ALIAS left
// INTENT or UNKNOWN, and closes it: applied -> CONFIRMED, not applied -> FAILED
// (ErrNotApplied), and a read that cannot decide leaves it and says so
// (engine.ErrIndeterminate, surfaced as AWS_RESULT_UNKNOWN for resume).
func (x *executor) resolvePendingMove(key string) (moveOutcome, error) {
	last, ok := x.kit.Engine.Last()
	m, moved := x.lastMove[key]
	if !ok || !moved || last.Kind != model.StepUpdateAlias || (last.Status != model.StepIntent && last.Status != model.StepUnknown) {
		return moveNothingPending, nil
	}
	routing := map[string]float64{m.Version: 1}
	if m.GreenPercent < 100 {
		blue := float64(100-m.GreenPercent) / 100
		routing = map[string]float64{m.Blue: blue, m.Version: 1 - blue}
	}
	v := engine.NewVerifier(x.r.d.Clients.reader(), x.r.in.Alias, engine.WithGuard(x.s.Lease.Guard), engine.WithSettle(engine.DefaultSettle, x.r.clk.Sleep))
	_, err := x.kit.Engine.Resolve(x.ctx, engine.ResolveSpec{Function: m.Function, Verify: v.UpdateAlias(observe.Target{Key: key, Name: m.Function}, routing)})
	var failed *engine.StepFailedError
	switch {
	case err == nil:
		return moveConfirmed, nil
	case errors.As(err, &failed) && errors.Is(err, engine.ErrNotApplied):
		return moveNotApplied, err
	}
	return moveIndeterminate, err
}

// causeBox carries an error through RollbackAfterFailure.
type causeBox struct{ err error }

func (c *causeBox) Error() string { return c.err.Error() }
func (c *causeBox) Unwrap() error { return c.err }

// validateService is the VALIDATE_SERVICE of L2 (see validationSet).
func (x *executor) validateService() error {
	for _, kp := range x.validationSet() {
		p, b := kp.p, x.baselines[kp.key]
		if v := x.versions[kp.key]; v != "" {
			p.Version = v
		}
		if x.kit.Alias == nil {
			return &MissingClientError{Kind: model.StepValidateService, Client: "Lambda invoker and CloudWatch"}
		}
		if err := x.rollbackIfMoved(kp.key, p, b, x.kit.Alias.ValidateService(x.ctx, p, b)); err != nil {
			return err
		}
		if p.Health.Enabled {
			x.validatedPassed = true
		}
	}
	return nil
}

// syncTriggers runs SYNC_TRIGGERS: the sync, or the removal of stale triggers.
// X8 removes only behind a VALIDATE_SERVICE with a passed healthcheck; without
// one (no healthcheck anywhere) the removal is skipped and reported, never forced.
func (x *executor) syncTriggers(ps PlanStep) error {
	if ps.Spec.RemoveStale && !x.validatedPassed {
		x.warn("stale triggers of " + ps.Function + " were not removed: no function was validated with a passed healthcheck. " + Workaround)
		return nil
	}
	if x.kit.Triggers == nil {
		return &MissingClientError{Kind: ps.Kind, Client: "Lambda triggers"}
	}
	if !ps.Spec.RemoveStale {
		_, err := x.kit.Triggers.Sync(x.ctx, *ps.Spec.Triggers)
		return err
	}
	_, err := x.kit.Triggers.RemoveStale(x.ctx, *ps.Spec.Triggers)
	return err
}

func (x *executor) warn(msg string) { x.warnings = append(x.warnings, msg) }

// result builds the Result of this run at its current state.
func (x *executor) result() *Result {
	return &Result{OpID: x.opID, Status: x.status, Warnings: slices.Clone(x.warnings)}
}

// failStep ends a plan whose step failed. When the failure came after the alias of a
// function moved, that function was restored (and validated) and it is the ONLY
// function whose alias moved in this run, the previous version is back everywhere the
// run touched an alias: the operation turns to ROLLBACK and closes ROLLED_BACK (S5,
// with the fence), as the default deploy ends restored and failed. Everything else
// blocks for a person (R4): a failure with more than one alias moved, a step left
// INTENT or UNKNOWN (resume resolves it), a rollback that failed, a failure of a step
// that is not about one function (HTTP API, triggers). Code, configuration and the
// fields outside the version are NOT reverted.
func (x *executor) failStep(err error) (*Result, error) {
	if x.justRestored != "" && len(x.attempted) == 1 && x.attempted[x.justRestored] && x.ctx.Err() == nil {
		if werr := x.writeOpDir(model.OpRollingBack, model.PhaseRestoring, model.DirectionRollback); werr != nil {
			return x.fail(errors.Join(err, werr))
		}
		return x.closeWith(model.DirectionRollback, err)
	}
	return x.fail(err)
}

// fail blocks the operation for err and returns the Result with *BlockedError.
func (x *executor) fail(err error) (*Result, error) {
	if cause := context.Cause(x.ctx); x.ctx.Err() != nil && cause != nil && !errors.Is(err, cause) {
		err = errors.Join(err, cause) // the work context was canceled: say why (lease)
	}
	return x.block(blockReasonOf(err), x.failedStep(err), err)
}

// block writes the block with a context of its own: the work context is often
// already canceled when the reason is a lease that could not be renewed, and
// GuardWrite plus the fence decide whether the write is still ours.
func (x *executor) block(reason model.BlockReason, step int64, cause error) (*Result, error) {
	bctx, cancel := context.WithTimeout(context.WithoutCancel(x.ctx), blockTimeout)
	defer cancel()
	res := x.result()
	if berr := recover.Block(bctx, x.r.d.Store, x.s.Lease, recover.BlockInput{OpID: x.opID, Reason: reason, Step: step}); berr != nil {
		telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeFailed, BlockReason: reason, BlockStep: step})
		res.BlockReason, res.BlockStep = reason, step // what it would have written
		return res, errors.Join(cause, fmt.Errorf("run: could not write the block (%s): %w", reason, berr))
	}
	telemetry.Event(x.s.Ctx, telemetry.EventBlocked)
	telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeBlocked, BlockReason: reason, BlockStep: step})
	res.Status, res.BlockReason, res.BlockStep = model.OpBlocked, reason, step
	return res, &BlockedError{OpID: x.opID, Reason: reason, Cause: cause}
}
