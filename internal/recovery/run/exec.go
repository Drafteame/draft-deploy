package run

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/secretsync"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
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
	// FailReason and FailedStep are set when the operation ended FAILED (no traffic changed).
	FailReason model.FailReason
	FailedStep int64
	// Warnings are things the operator should know that did not stop the deploy
	// (a trigger cleanup that was skipped, a function rolled out without a
	// healthcheck). Names only, no values.
	Warnings []string
	// Measurements are the `stage-metrics function=<f> firstDatapointAfterSec=<n|none> minInvocationsAfterSec=<n|none>
	// invocations=<n> errors=<n> stage=<pct>` lines of the stage holds, one per function with traffic and stage.
	Measurements []string
	// Functions are the functions that rolled out (class of the live version, versions from and to), for outcome.json.
	Functions []outcome.Function
	// PreviousCommit, RollbackStartedAt and RollbackFinishedAt are set when the operation closed ROLLED_BACK, for outcome.json:
	// the commit the functions went back to ("" when not known for certain) and when the first alias went back and the last
	// one finished (Unix seconds UTC, 0 when not measured).
	PreviousCommit, PreviousVersion       string
	RollbackStartedAt, RollbackFinishedAt int64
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
		baselines: map[string]alias.Baseline{}, versions: map[string]string{}, attempted: map[string]bool{}, restored: map[string]bool{}, lastMove: map[string]alias.Move{}, unvalidated: map[string]bool{}, dataSeen: map[string]bool{},
		keyOfName: map[string]string{}, failedRows: map[string]model.Step{}, opRev: s.Op.Revision, status: s.Op.Status, phase: s.Op.Phase,
	}
	for _, f := range s.Plan.Functions {
		x.keyOfName[f.Name] = f.Key
	}
	x.warnings = append(x.warnings, s.planWarnings...)
	return x
}

// executor carries the state of one Execute. With concurrency 1 the steps run one at a time; with more
// (exec_parallel.go) the lane workers share the maps below under mu, and the aggregation after the join
// reads them quiescent.
type executor struct {
	// finFixed is the fixed waits of the finalize phase so far (the stable waits of the final observation),
	// for the split logged by timedFinal. Written by the run goroutine only.
	finFixed time.Duration
	mu       sync.Mutex // the per-function maps and warnings; never held across a call to AWS or a sleep
	// parallel is set while the phases run in a worker pool: a failing function does not restore its own
	// alias in the step (the restore of every moved alias is one pooled pass after the join).
	parallel bool
	// rbStart and rbEnd bracket the alias restores of this run (first one started, last one finished); zero when none.
	rbStart, rbEnd time.Time
	// resuming: the staged release runs for a resumed operation (resume_staged.go): a move already done is not repeated.
	resuming bool
	// rplan is the strategy.Plan of this run (nil without Input.Resolved); forceDirect: the plan degraded a
	// gradual to direct, so every function flips at once whatever its Params.Strategy says.
	rplan       *strategy.Plan
	forceDirect bool
	// planSince is when the first stage of a progressive plan was moved: the cumulative judgment reads the new version from
	// there in every stage (CloudWatch holds the counters, so a resumed run reads the same range as the one that died).
	planSince time.Time
	// rowFixed: failedRow was chosen by the aggregation of a parallel run (nil is an answer); noteFailed keeps it.
	rowFixed bool
	// failedRows are the ledger rows that were failing, by function key (failedRow is the first one).
	failedRows map[string]model.Step
	// laneCauses is why each lane failed, by function key (the first cause wins); failStep writes them to the FUNCTION rows.
	laneCauses map[string]error
	causesDone bool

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
	moveOrder    []string              // function keys in the order their alias was first asked to move
	unvalidated  map[string]bool       // restored, but the validation after the restore failed
	dataSeen     map[string]bool       // functions whose new version has shown a datapoint in a CloudWatch read of this run
	failedRow    *model.Step           // the ledger step that was failing when the first error arrived
	justRestored string                // the function restored by the step that is failing
	keyOfName    map[string]string

	opRev           int64
	status          model.OpStatus
	phase           model.Phase
	validatedPassed bool
	warnings        []string
	measurements    []string
	// secretsResult is what this run's SYNC_SECRETS step wrote (names and versions), for the warning of a run that
	// does not complete; secretsWarned says it was reported.
	secretsResult *secretsync.Result
	secretsWarned bool
}

func (x *executor) execute() (*Result, error) {
	if err := x.start(); err != nil {
		return x.failBeforeAlias(err)
	}
	x.r.prog.prepareDone()
	x.warnLatest()
	x.warnConcurrency()
	if x.r.in.concurrency() > 1 {
		return x.executeParallel()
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
	pending := map[string]bool{}
	for _, ps := range x.plan.Steps {
		if _, done := x.baselines[ps.Function]; ps.Spec.Alias != nil && !done {
			pending[ps.Function] = true
		}
	}
	x.r.prog.baselinesBegin(len(pending))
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
		p := *ps.Spec.Alias
		p.Observed = x.observedAlias(p.Function)
		b, err := x.kit.Alias.Baseline(x.ctx, p)
		if err != nil {
			return err
		}
		x.baselines[ps.Function] = b
		x.r.prog.baselined()
		telemetry.SetFunctionPrevious(x.ctx, p.Function, b.BlueVersion)
		if b.TrafficReason == alias.TrafficReasonReadFailed {
			// The span says it too (validation.traffic_class=unmeasured): the release goes on, as its plan says.
			x.warn(fmt.Sprintf("function %s: the traffic of the live version could not be measured (%s): %s", ps.Function, b.TrafficReason, unmeasuredConsequence(x.r.in.Resolved)))
		}
	}
	x.r.prog.sub("baselines")
	// Persist every Baseline BEFORE the first alias of any function moves, so a crash
	// after a move leaves what R3 and R4 need (CONTRACTS, contract-11).
	if err := x.persistBaselines(); err != nil {
		return err
	}
	// The reason and the actor of an IAM removal go into the OP now, in the write that moves it to RUNNING and
	// before the first step: a crash or a resume then finds the authorization in the OP (resume has no flag).
	return x.writeOpWith(model.OpRunning, x.firstPhase(), model.DirectionForward, append(append(x.iamRemovalAudit(), x.routeRemovalAudit()...), x.secretsAudit()...))
}

// iamRemovalAudit is the iamRemovalReason and iamRemovalActor of the OP (DEV-904): only when the deploy carries
// --allow-iam-removal and the rule found something to remove (a flag with nothing to remove leaves no trace),
// and only once (a resumed operation already has them).
func (x *executor) iamRemovalAudit() []store.Change {
	in := x.r.in
	if !in.AllowIAMRemoval || in.IAMReason == "" || !x.plan.IAM.RemovalAuthorized || x.s.Op.IAMRemovalReason != "" {
		return nil
	}
	return []store.Change{store.Set("iamRemovalReason", in.IAMReason), store.Set("iamRemovalActor", iamActor(in.IAMActor))}
}

// routeRemovalAudit is the routeRemovalReason and routeRemovalActor of the OP: only when the deploy carries
// --allow-route-removal and the reimport removes routes (a flag with nothing to remove leaves no trace), and only once.
func (x *executor) routeRemovalAudit() []store.Change {
	in := x.r.in
	if in.HTTPAPI == nil || !in.HTTPAPI.Desired.AllowRouteRemoval || len(in.HTTPAPI.Desired.RoutesToRemove) == 0 || in.RouteRemovalReason == "" || x.s.Op.RouteRemovalReason != "" {
		return nil
	}
	return []store.Change{store.Set("routeRemovalReason", in.RouteRemovalReason), store.Set("routeRemovalActor", iamActor(in.RouteRemovalActor))}
}

// observedAlias is the alias of the function as the observation of the plan (this process,
// moments ago) read it, so the Baseline makes no GetAlias of its own. nil when the plan did
// not observe the function.
func (x *executor) observedAlias(name string) *alias.ObservedAlias {
	for _, fs := range x.s.Observed.Functions {
		if fs.Name == name {
			return &alias.ObservedAlias{Exists: fs.AliasName != "", Routing: fs.AliasRouting}
		}
	}
	return nil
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
	return x.writeOpWith(status, phase, dir, nil)
}

// writeOpWith is writeOpDir with more changes for the same OP row.
func (x *executor) writeOpWith(status model.OpStatus, phase model.Phase, dir model.Direction, extra []store.Change) error {
	changes := append([]store.Change{store.Set("status", status), store.Set("phase", phase)}, extra...)
	if dir != model.DirectionForward {
		changes = append(changes, store.Set("direction", dir))
	}
	w := store.UpdateRow(model.Key{PK: x.s.PK, SK: model.OpSK(x.opID)}, x.opRev, changes,
		store.Eq("direction", model.DirectionForward))
	_, err := retryWrite(x.ctx, x.r.clk, func() (store.WriteInfo, error) { return x.s.Lease.TransactInfo(x.ctx, w) })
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
	case model.StepSyncSecrets:
		if k.Secrets == nil {
			return &MissingClientError{Kind: ps.Kind, Client: "Secrets Manager"}
		}
		res, err := k.Secrets.Sync(x.ctx, *sp.Secrets)
		if err == nil {
			x.noteSecretsSynced(res.Result)
		}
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
		x.mu.Lock()
		x.versions[ps.Function] = res.Version
		x.mu.Unlock()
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
	if !x.wasAttempted(key) {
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
	x.mu.Lock()
	p.Version = x.versions[ps.Function]
	x.mu.Unlock()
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
	err = x.kit.Alias.Preflight(x.ctx, p, b)
	var he *alias.HealthcheckError
	if errors.As(err, &he) {
		he.LiveVersion = b.BlueVersion // the outcome says what keeps serving
	}
	return err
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
		x.markAttempt(ps.Function)
		m := forward(percent, b.BlueVersion)
		x.mu.Lock()
		x.lastMove[ps.Function] = m
		x.mu.Unlock()
		_, merr := x.kit.Alias.MoveAlias(x.ctx, m)
		return merr
	}
	switch {
	case b.BlueVersion == "": // a new alias: nothing to roll back to
		x.markAttempt(ps.Function)
		_, err = x.kit.Alias.MoveAlias(x.ctx, forward(100, ""))
		return err
	case p.Strategy == deployer.RolloutStrategyDirect || x.forceDirect:
		return x.rollbackIfMoved(ps.Function, p, b, move(100))
	}
	for _, percent := range cfg.Steps {
		if percent == 100 {
			break
		}
		if err := move(percent); err != nil {
			return x.rollbackIfMoved(ps.Function, p, b, err)
		}
		if err := x.validateAt(p, b, int64(percent), false, cfg.Interval); err != nil {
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
	if p.Strategy == deployer.RolloutStrategyDirect || x.forceDirect {
		// X6 runs no stage validation for a direct flip (Controller.Rollout does
		// Preflight, the move and ValidateService): there is no baseline traffic to
		// compare with. The field that needs a wait (provisioned concurrency) waits in
		// its own step until READY.
		return nil
	}
	return x.rollbackIfMoved(ps.Function, p, b, x.validateAt(p, b, 100, true, x.r.in.rolloutPolicy().Bake))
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
	x.noteFailedOf(key)
	x.noteLaneCause(key, cause)
	if b.BlueVersion == "" {
		return cause
	}
	x.annotateRollback(key, b, cause)
	// The cause travels in a box so that "the rollback and its validation went
	// through" is a pointer comparison (errors of any type are not always comparable).
	box := &causeBox{err: cause}
	var rolledBack bool
	var err error
	switch outcome, rerr := x.resolvePendingMove(key); outcome {
	case moveConfirmed:
		// A move left INTENT/UNKNOWN that AWS shows applied: it is CONFIRMED now, and
		// the restore is the same one RollbackAfterFailure does.
		if x.parallel {
			return cause // the pooled restore after the join puts it back (judged from AWS)
		}
		rolledBack, err = x.timedRestore(func() (bool, error) { return x.kit.Alias.RestoreAfterResolvedMove(x.ctx, p, b, box) })
	case moveNotApplied:
		// The step is FAILED (verified not applied): nothing moved, nothing to restore.
		// The error is the verified one, not the lost answer, so it blocks as a failed
		// check and not as an unknown result.
		return fmt.Errorf("the alias move was verified not applied: %w", rerr)
	case moveIndeterminate:
		return errors.Join(cause, rerr)
	default:
		if x.moveNeverApplied(key, cause) {
			// The move of this function was verified not applied (or AWS rejected it
			// outright) and no earlier move of it is in the ledger: the alias never left the
			// previous version, so there is nothing to restore and no restore row to write.
			// Whether the operation ends FAILED or ROLLED_BACK is decided in failStep by
			// what the OTHER functions moved.
			return cause
		}
		if x.parallel {
			return cause // see above
		}
		rolledBack, err = x.timedRestore(func() (bool, error) { return x.kit.Alias.RollbackAfterFailure(x.ctx, p, b, x.wasAttempted(key), box) })
	}
	if rolledBack && err == error(box) {
		x.mu.Lock()
		x.restored[key], x.justRestored = true, key
		x.mu.Unlock()
		return cause
	}
	if err == error(box) {
		return cause
	}
	if rolledBack {
		x.mu.Lock()
		x.unvalidated[key] = true // the alias is back, the validation after it failed
		x.mu.Unlock()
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
	x.mu.Lock()
	m, moved := x.lastMove[key]
	x.mu.Unlock()
	last, ok := x.lastFor(m.Function)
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
	if last, ok := x.lastFor(m.Function); ok && last.Status.IsClosed() {
		x.setFailedRow(key, last) // the step that was pending is closed now: judge it as it is
	}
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
		if err := x.validateOne(kp); err != nil {
			return err
		}
	}
	return nil
}

// validateOne is the VALIDATE_SERVICE of one function of the validation set.
func (x *executor) validateOne(kp keyedParams) error {
	p, b := kp.p, x.baselines[kp.key]
	x.mu.Lock()
	v := x.versions[kp.key]
	x.mu.Unlock()
	if v != "" {
		p.Version = v
	}
	if x.kit.Alias == nil {
		return &MissingClientError{Kind: model.StepValidateService, Client: "Lambda invoker and CloudWatch"}
	}
	if err := x.rollbackIfMoved(kp.key, p, b, x.kit.Alias.ValidateService(x.ctx, p, b)); err != nil {
		return err
	}
	if p.Health.Enabled {
		x.mu.Lock()
		x.validatedPassed = true
		x.mu.Unlock()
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
		in := *ps.Spec.Triggers
		in.Warn = x.warn
		_, err := x.kit.Triggers.Sync(x.ctx, in)
		return err
	}
	in := *ps.Spec.Triggers
	in.Warn = x.warn
	_, err := x.kit.Triggers.RemoveStale(x.ctx, in)
	return err
}

// warnLatest reports the settings of $LATEST that differ from the manifest
// (changed outside the deploy) and whether this deploy overwrites them. Field
// names only: a value (an environment variable, for one) never reaches the report.
func (x *executor) warnLatest() {
	for _, f := range x.plan.Functions {
		if len(f.LatestOnlyFields) == 0 {
			continue
		}
		fields := strings.Join(f.LatestOnlyFields, ", ")
		if slices.ContainsFunc(x.plan.Steps, func(s PlanStep) bool { return s.Kind == model.StepUpdatePublishedConfig && s.Function == f.Key }) {
			x.warn(fmt.Sprintf("the $LATEST configuration of %s differs from the manifest in: %s; this deploy overwrites it with the manifest", f.Key, fields))
		} else {
			x.warn(fmt.Sprintf("the $LATEST configuration of %s differs from the manifest in: %s; this deploy publishes no version of it, so the next deploy that does will overwrite it", f.Key, fields))
		}
	}
}

// warnConcurrency reports the provisioned and reserved concurrency that differ
// from the baseline (autoscaling or a manual change). They are not drift and
// never block. The deploy is declarative, as the non-recoverable one: when the
// plan removes the value (the service configuration does not declare it) or sets
// another one, the line is a warning that says so; when the plan takes no action
// on the field it is an info line. Numbers only.
func (x *executor) warnConcurrency() {
	for _, i := range x.plan.Drift.Info {
		change := x.concurrencyChange(i.Function, i.Field)
		head := fmt.Sprintf("%s of %s is %s in AWS and was %s in the baseline", i.Field, i.Function, i.Observed, i.Baseline)
		switch {
		case change == nil:
			x.warn("info: " + head + "; this is not drift and this deploy does not change it")
		case change.Remove:
			x.warn("warning: " + head + "; it will be removed because the service configuration does not declare it (same as the non-recoverable deploy)")
		default:
			x.warn(fmt.Sprintf("warning: %s; it will be set to %d", head, change.Value))
		}
	}
}

// concurrencyChange is the plan's change of a concurrency field of a function, nil when the plan has none.
func (x *executor) concurrencyChange(function, field string) *ConcurrencyChange {
	for _, ps := range x.plan.Steps {
		if ps.Kind == model.StepUpdateUnpublishedField && ps.Function == function && ps.Field == field && ps.Spec.Concurrency != nil {
			return ps.Spec.Concurrency
		}
	}
	return nil
}

// measure records one stage-metrics line (the CloudWatch ingestion latency study); it is not a warning.
func (x *executor) measure(line string) {
	x.mu.Lock()
	x.measurements = append(x.measurements, line)
	x.mu.Unlock()
}

func (x *executor) warn(msg string) {
	x.mu.Lock()
	x.warnings = append(x.warnings, msg)
	x.mu.Unlock()
}

// wasAttempted: the alias of the function was asked to move.
func (x *executor) wasAttempted(key string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.attempted[key]
}

// result builds the Result of this run at its current state.
func (x *executor) result() *Result {
	x.mu.Lock()
	defer x.mu.Unlock()
	var fns []outcome.Function
	for key, b := range x.baselines {
		// Percent is the last move attempted: it says where the alias stands when the run stops between steps (interrupted).
		fns = append(fns, outcome.Function{Name: key, Class: string(b.Traffic), From: b.BlueVersion, To: x.versions[key], Percent: x.lastMove[key].GreenPercent})
	}
	slices.SortFunc(fns, func(a, b outcome.Function) int { return strings.Compare(a.Name, b.Name) })
	return &Result{OpID: x.opID, Status: x.status, Warnings: slices.Clone(x.warnings), Measurements: slices.Clone(x.measurements), Functions: fns}
}

// verifiedNotAppliedMove: the step that failed is an UPDATE_ALIAS the engine closed FAILED
// because a verify read AWS and the move was not there.
func (x *executor) verifiedNotAppliedMove(err error) bool {
	row := x.failedRow
	return row != nil && row.Kind == model.StepUpdateAlias && row.Status == model.StepFailed && errors.Is(err, engine.ErrNotApplied)
}

// closeFailed ends the operation FAILED with store.CloseFailed (VERIFIED_NOT_APPLIED).
// The write goes through retryWrite (backoff, bounded): the SAME FailInput is re-sent after a transient
// error (a re-send of an applied close is recognised as ours); never after ErrTransactionCanceled (the lease or
// the OP is no longer ours), ErrLeaseLost nor ErrInvalidInput. If it cannot be closed the operation
// BLOCKS with the detail (AWS_ERROR).
func (x *executor) closeFailed(cause error) (*Result, error) { return x.closeFailedAbsent(cause, 0) }

// closeFailedAbsent is closeFailed for a close that rests on "the INTENT of step absentStep never landed" (absentStep > 0):
// the transaction also checks that the row is still absent, so a late INTENT makes the close fail (and the op BLOCK) instead
// of leaving a FAILED op with an orphan INTENT row.
func (x *executor) closeFailedAbsent(cause error, absentStep int64) (*Result, error) {
	// An UPDATE_CODE or UPDATE_PUBLISHED_CONFIG that already applied to $LATEST reaches an
	// event source mapping that is bound to it: the service must not be reported as "no
	// traffic changed" and released. Same check as for ROLLED_BACK (F21): also when the
	// mappings cannot be read.
	if x.latestIsReferenced() {
		return x.fail(errors.Join(cause, errors.New("run: not closed FAILED: an event source mapping delivers to $LATEST (or the mappings cannot be read) and the applied code or configuration is not reverted")))
	}
	// Not when the close rests on a step number that must stay absent (absentStep): a delete would take it.
	if absentStep == 0 {
		if err := x.deleteCreatedOnFailed(); err != nil {
			return x.fail(errors.Join(cause, fmt.Errorf("run: deleting the functions this operation created: %w", err)))
		}
	}
	op, err := x.r.d.Store.GetOp(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return x.fail(errors.Join(cause, fmt.Errorf("run: read OP before the failed close: %w", err)))
	}
	var step int64
	if x.failedRow != nil {
		step = stepSeq(*x.failedRow)
	}
	in := store.FailInput{
		PK: x.s.PK, OpID: x.opID, OpRevision: op.Revision, Fence: x.s.Lease.Fence(), BaseGeneration: op.BaseGeneration,
		FromStatus: op.Status, Reason: model.FailVerifiedNotApplied, FailedStep: step, RequireAbsentStep: absentStep,
	}
	if x.s.renewer != nil {
		x.s.renewer.Stop() // the close releases the lease
	}
	_, err = retryWrite(x.ctx, x.r.clk, func() (store.WriteInfo, error) { return store.WriteInfo{}, x.r.d.Store.CloseFailed(x.ctx, in) })
	if err != nil {
		return x.fail(errors.Join(cause, fmt.Errorf("run: could not close the operation FAILED: %w", err)))
	}
	telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeFailed})
	res := x.result()
	res.Status, res.FailReason, res.FailedStep = model.OpFailed, model.FailVerifiedNotApplied, step
	return res, &OperationFailedError{OpID: x.opID, Reason: model.FailVerifiedNotApplied, Step: step, Cause: cause}
}

// markAttempt records that the alias of a function was asked to move (and the order).
func (x *executor) markAttempt(key string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.attempted[key] {
		x.moveOrder = append(x.moveOrder, key)
	}
	x.attempted[key] = true
}

// noteFailed remembers the ledger step that was failing when the first error arrived,
// before a rollback adds steps after it.
func (x *executor) noteFailed() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.failedRow != nil || x.rowFixed {
		return
	}
	if last, ok := x.kit.Engine.Last(); ok {
		x.failedRow = &last
	}
}

// noteFailedOf is noteFailed for the lane of one function: it records the last row of THAT lane.
func (x *executor) noteFailedOf(key string) {
	last, ok := x.lastFor(x.nameOf(key))
	if !ok {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, noted := x.failedRows[key]; !noted {
		x.failedRows[key] = last
	}
	if x.failedRow == nil {
		x.failedRow = &last
	}
}

// lastFor is the last ledger step the caller should judge for a function: with the pool, the last row of ITS lane
// (the others keep running); one step at a time, the last row of the ledger, as it always was.
func (x *executor) lastFor(name string) (model.Step, bool) {
	if x.parallel {
		return x.kit.Engine.LastOf(name)
	}
	return x.kit.Engine.Last()
}

// setFailedRow records the row to judge for a function (a resolved pending move), overwriting.
func (x *executor) setFailedRow(key string, row model.Step) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.failedRows[key] = row
	x.failedRow = &row
}

// failBeforeAlias ends a run in which NO alias was moved (and none is pending). When the
// failure is a DEFINITE rejection (see definiteRejection) the traffic never left the
// previous version and nothing is left to resolve, so the operation closes FAILED
// (store.CloseFailed: service AVAILABLE, generation and baseline unchanged, exit 1) and a
// plain re-deploy proceeds. Anything else, in particular any UNCERTAIN result of a
// mutating step, BLOCKS for a person as it always did. What an earlier step of this run
// already applied to $LATEST (code, configuration, published versions) is NOT reverted.
func (x *executor) failBeforeAlias(err error) (*Result, error) {
	if len(x.moveOrder) == 0 && x.noAliasTouched() && definiteRejection(err) && x.stepNotApplied(err) {
		return x.closeFailed(err)
	}
	return x.fail(err)
}

// intentNotWritten: the INTENT of a step could not be written (the write ran out of retries) and the ledger
// PROVES that it is not there. A timeout does not prove that the write did not land, so the ledger is read
// (consistently, ListSteps) and the answer needs all of these:
//
//   - the error is the INTENT write of a step that ran out of retries (engine.WriteError with Intent, and
//     engine.ErrWriteRetriesExhausted: not a lost lease, not a condition that failed);
//   - the ledger could be read, and it has NO row for that step (an INTENT that landed with its answer lost
//     is a step open for resume, and the operation blocks as it always did);
//   - noAliasTouched on that same read: no alias moved and no step is pending. The INTENT write fails
//     BEFORE any Lambda call, so the step changed nothing; an INTENT of a step AFTER an alias moved is not
//     "before the alias" and keeps its route (ROLLED_BACK or BLOCKED).
//
// When the ledger cannot be read the answer is no: the operation BLOCKS with the write error.
func (x *executor) intentNotWritten(err error) bool {
	var we *engine.WriteError
	if !errors.As(err, &we) || !we.Intent || !errors.Is(err, engine.ErrWriteRetriesExhausted) || x.ctx.Err() != nil {
		return false
	}
	rows, rerr := x.r.d.Store.ListSteps(x.ctx, x.s.PK, x.opID)
	if rerr != nil {
		return false
	}
	sk := model.StepSK(x.opID, we.Seq)
	if slices.ContainsFunc(rows, func(r model.Step) bool { return r.SK == sk }) {
		return false
	}
	return noAliasTouchedIn(rows)
}

// noAliasTouched: no alias moved and nothing is pending. Verified in the ledger, not only
// in this process (see noAliasTouchedIn). A ledger that cannot be read counts as "not verified".
func (x *executor) noAliasTouched() bool {
	if x.ctx.Err() != nil {
		return false
	}
	rows, err := x.r.d.Store.ListSteps(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return false
	}
	return noAliasTouchedIn(rows)
}

// noAliasTouchedIn: there is no UPDATE_ALIAS row CONFIRMED, INTENT or UNKNOWN (a FAILED one is
// a move that AWS rejected or that a read proved not applied) and no step left INTENT or UNKNOWN.
func noAliasTouchedIn(rows []model.Step) bool {
	return !slices.ContainsFunc(rows, aliasMayHaveMoved)
}

// aliasMayHaveMoved is the one definition of "an alias may have left its previous version"
// for a ledger row: a CONFIRMED UPDATE_ALIAS, or any step left INTENT or UNKNOWN.
func aliasMayHaveMoved(r model.Step) bool {
	return r.Status == model.StepIntent || r.Status == model.StepUnknown || (r.Kind == model.StepUpdateAlias && r.Status == model.StepConfirmed)
}

// moveNeverApplied says that the failure that reached rollbackIfMoved is the UPDATE_ALIAS of
// this function closed FAILED because a verify read AWS and the move was not there, or
// because AWS rejected the call outright, and that no other UPDATE_ALIAS of the function
// is CONFIRMED, INTENT or UNKNOWN in the ledger (an earlier stage that moved, or a
// previous process of a resumed run). Read before this run writes any restore row. A ledger
// that cannot be read counts as "may have moved" (the restore runs, as it always did).
func (x *executor) moveNeverApplied(key string, cause error) bool {
	last, ok := x.lastFor(x.nameOf(key))
	if !ok || last.Kind != model.StepUpdateAlias || last.Status != model.StepFailed || x.ctx.Err() != nil {
		return false
	}
	var sf *engine.StepFailedError
	if !errors.Is(cause, engine.ErrNotApplied) && !(errors.As(cause, &sf) && definiteRejection(cause)) {
		return false
	}
	rows, err := x.r.d.Store.ListSteps(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return false
	}
	name := x.nameOf(key)
	return !slices.ContainsFunc(rows, func(r model.Step) bool {
		return r.Kind == model.StepUpdateAlias && r.Function == name && aliasMayHaveMoved(r)
	})
}

// definiteRejection says that the call (or check) that failed did not take effect:
//
//   - a failed healthcheck, CloudWatch that cannot measure the baseline, or a missing
//     healthcheck where one is required (checks that run before the alias moves);
//   - a step the engine closed FAILED because AWS rejected the call outright: a permission
//     (ClassPermission), an invalid request (ClassValidation) or throttling that ran out its
//     retries (ClassThrottle);
//   - a throttle that did not come out of an engine step (a read the retrying client gave up on).
//
// A throttle is AWS refusing the call before it runs, and the engine only repeats a call after a
// throttle or a busy function, never after a timeout or a 5xx (those go to Verify as UNKNOWN), so
// an exhausted throttle never hides an applied attempt. NOT definite, and so never closes FAILED:
// a throttle of a DynamoDB WRITE (engine.WriteError, ErrWriteRetriesExhausted): the state store
// may or may not hold the row, which is not an AWS call being refused; a step left UNKNOWN (its
// Verify read could not tell); and an exhausted retry whose last error is a conflict.
//
// A multi-call step that failed without a verify (SYNC_TRIGGERS, RECONCILE_HTTP_API,
// ENSURE_IAM) may have applied part of its calls: the callers also require stepNotApplied.
//
// Never definite: a lost or unknown result, a stale revision, timeouts and 5xx on a mutation.
func definiteRejection(err error) bool {
	var he *alias.HealthcheckError
	switch {
	case errors.Is(err, engine.ErrResultUnknown):
		return false
	case isPlainThrottle(err):
		return true
	case errors.Is(err, alias.ErrBaselineUnavailable), errors.Is(err, alias.ErrHealthcheckRequired), errors.Is(err, alias.ErrHealthcheck), errors.As(err, &he):
		return true
	}
	var sf *engine.StepFailedError
	if !errors.As(err, &sf) || errors.Is(err, engine.ErrWriteRetriesExhausted) {
		return false
	}
	class := telemetry.ClassifyError(sf.Err)
	if class == telemetry.ClassThrottle {
		// AWS refused the call every time: nothing was applied, whether or not a Verify read confirmed it.
		return true
	}
	if errors.Is(err, engine.ErrNotApplied) || errors.Is(err, engine.ErrRetriesExhausted) {
		return false
	}
	return class == telemetry.ClassPermission || class == telemetry.ClassValidation
}

// failStep ends a plan whose step failed. When an alias moved (the alias of ANY
// function of this run), every moved function is restored, in REVERSE order of the
// movement and without stopping at the first restoration that fails, each one
// validated (alias.Controller.RestoreAfterResolvedMove: the restore, VALIDATE_SERVICE
// and the join of errors); a pending UPDATE_ALIAS (INTENT/UNKNOWN) is resolved with X2's
// Verify first. The operation then turns to ROLLBACK and closes ROLLED_BACK ONLY when
// every restoration was validated AND the step that failed is verified not applied
// (see stepNotApplied). Otherwise it BLOCKS for a person (R4), with the detail of which
// functions came back and which did not. Code, configuration and the fields outside
// the version are NOT reverted. A failure with no alias moved closes FAILED when it is a verified-not-applied UPDATE_ALIAS or a
// definite rejection and blocks otherwise (failBeforeAlias). Which of the two follows the FINAL state: a
// move that was verified not applied or rejected is not restored (moveNeverApplied), so only a function
// that really moved (and was restored here) makes the run ROLLED_BACK.
func (x *executor) failStep(err error) (*Result, error) {
	x.warnSecretsStay()
	x.noteFailed()
	x.recordLaneCauses(err)
	// A restoration made inside the step (the failing function's own) that was left
	// UNKNOWN is what needs resolving: the block names it, not the original failure.
	var pending *engine.UnknownError
	if x.failedRow != nil && errors.As(err, &pending) && pending.Seq > stepSeq(*x.failedRow) {
		return x.block(model.BlockAWSResultUnknown, pending.Seq, err)
	}
	if x.intentNotWritten(err) {
		x.failedRow = nil // no step failed: the one whose INTENT is missing does not exist
		var we *engine.WriteError
		errors.As(err, &we)
		return x.closeFailedAbsent(err, we.Seq)
	}
	if len(x.moveOrder) == 0 || x.ctx.Err() != nil {
		return x.failBeforeAlias(err)
	}
	if len(x.kit.Engine.Open()) > 0 {
		// A pending UPDATE_ALIAS was resolved by rollbackIfMoved when it was the step of
		// a function; anything still pending (the engine refuses further steps after it)
		// cannot be restored from here: resume resolves it.
		return x.fail(errors.Join(err, &RestoreError{Pending: true}))
	}
	rerr, did := x.restoreAll()
	if rerr != nil {
		// A restoration left INTENT or UNKNOWN is the thing to resolve: the block names its
		// step and says AWS_RESULT_UNKNOWN, not the original failure.
		var un *engine.UnknownError
		if errors.As(rerr, &un) {
			return x.block(model.BlockAWSResultUnknown, un.Seq, errors.Join(err, rerr))
		}
	}
	if rerr == nil && !did {
		// No alias had actually moved. When the failing step is an UPDATE_ALIAS that X2's
		// verify READ AWS for and found not applied, and every alias of the run was seen
		// unmoved (restoreAll found nothing to restore and nothing unreadable), no traffic
		// changed at all: the operation ends FAILED (S5 CloseFailed: released, AVAILABLE,
		// same generation, no baseline). The same when the move itself was DEFINITELY rejected
		// (an UPDATE_ALIAS FAILED by AccessDenied or an invalid request) and the ledger holds no
		// applied or pending move. Anything else blocks.
		if x.verifiedNotAppliedMove(err) || (x.noAliasTouched() && definiteRejection(err) && x.stepNotApplied(err)) {
			return x.closeFailed(err)
		}
		return x.fail(err)
	}
	if irr := x.confirmedIrreversible(); rerr == nil && len(irr) > 0 {
		rerr = &RestoreError{Restored: slices.Clone(x.moveOrder), Irreversible: irr}
	}
	if rerr == nil && x.stepNotApplied(err) {
		if werr := x.writeOpDir(model.OpRollingBack, model.PhaseRestoring, model.DirectionRollback); werr != nil {
			return x.fail(errors.Join(err, werr))
		}
		return x.closeWith(model.DirectionRollback, err)
	}
	if rerr == nil {
		rerr = &RestoreError{Restored: slices.Clone(x.moveOrder), StepNotVerified: true}
	}
	return x.fail(errors.Join(err, rerr))
}

// RestoreError says what the restoration of the aliases left: which functions came
// back validated and which did not, or why nothing was tried. It carries keys only.
type RestoreError struct {
	Restored        []string
	NotRestored     map[string]string // function key -> why
	Pending         bool              // the failing step is INTENT/UNKNOWN: nothing was tried
	StepNotVerified bool              // everything came back, but the failed step may have applied something
	Causes          []error           // what the restorations answered (so a pending one is seen)
	Irreversible    []string          // earlier CONFIRMED steps that are not undone here (DELETE_FUNCTION, RECONCILE_HTTP_API)
}

// Unwrap exposes what the restorations answered.
func (e *RestoreError) Unwrap() []error { return e.Causes }

func (e *RestoreError) Error() string {
	switch {
	case len(e.Irreversible) > 0:
		return fmt.Sprintf("aliases restored and validated (%v), but earlier confirmed steps are not undone here: %v", e.Restored, e.Irreversible)
	case e.Pending:
		return "aliases not restored: the failing step is INTENT or UNKNOWN and must be resolved first"
	case e.StepNotVerified:
		return fmt.Sprintf("aliases restored and validated (%v), but the failed step cannot be verified as not applied", e.Restored)
	}
	keys := slices.Sorted(maps.Keys(e.NotRestored))
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ": " + e.NotRestored[k]
	}
	return fmt.Sprintf("alias restoration: restored and validated %v; NOT restored or not validated: %v", e.Restored, parts)
}

// stepMode reads the top-level "mode" of STEP.desired (X8's apply or remove_stale).
func stepMode(desired string) string {
	var d struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal([]byte(desired), &d) != nil {
		return ""
	}
	return d.Mode
}

// confirmedIrreversible lists the kinds of the steps of this operation that are CONFIRMED
// and are not undone by restoring the aliases: a deleted function cannot come back, and
// an HTTP API whose stage was already promoted is undone by R4 (RestoreStage). SYNC_TRIGGERS
// and ENSURE_IAM are additive and idempotent and are ignored.
func (x *executor) confirmedIrreversible() []string {
	rows, err := x.r.d.Store.ListSteps(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return []string{"the ledger could not be read"}
	}
	var out []string
	for _, r := range rows {
		label := string(r.Kind)
		switch {
		case r.Status != model.StepConfirmed:
			continue
		case r.Kind == model.StepSyncTriggers && stepMode(r.Desired) == "apply":
			// The result does not say whether a trigger was ADDED or only left as it was:
			// with the alias restored, the old code would receive events of a new source, so
			// an apply is treated as possibly adding (a removal is ignored).
			label += " (apply)"
		case r.Kind != model.StepDeleteFunction && r.Kind != model.StepReconcileHTTPAPI:
			continue
		}
		if !slices.Contains(out, label) {
			out = append(out, label)
		}
	}
	return out
}

// restoreAll restores every moved function in reverse order and reports (nil when all
// of them came back validated). With a pool (Input.Concurrency above 1) the restores run in parallel:
// each reads its own alias from AWS, so they are independent; the report keeps the reverse order.
func (x *executor) restoreAll() (_ *RestoreError, did bool) {
	res := &RestoreError{NotRestored: map[string]string{}}
	keys := make([]string, 0, len(x.moveOrder))
	for i := len(x.moveOrder) - 1; i >= 0; i-- {
		keys = append(keys, x.moveOrder[i])
	}
	outs := make([]restoreOutcome, len(keys))
	if x.r.in.concurrency() > 1 {
		// The stop that ended the forward work must not stop the undo.
		x.forEach(len(keys), false, func(i int) error { outs[i] = x.restoreOne(engine.IgnoreStop(x.ctx), keys[i]); return nil })
	} else {
		for i, key := range keys {
			outs[i] = x.restoreOne(x.ctx, key)
		}
	}
	for i, key := range keys {
		o := outs[i]
		did = did || o.did
		switch {
		case o.restored:
			res.Restored = append(res.Restored, key)
		default:
			res.NotRestored[key] = o.why
		}
		if o.cause != nil {
			res.Causes = append(res.Causes, o.cause)
		}
	}
	if len(res.NotRestored) == 0 {
		return nil, did
	}
	return res, did
}

// restoreOutcome is what restoring one function came to.
type restoreOutcome struct {
	restored bool   // came back (or never left) and, when it had to be put back, validated
	did      bool   // an alias was really restored (it served the new version)
	why      string // when not restored
	cause    error  // what the restore answered
}

// restoreOne restores one function, reading its alias from AWS first (never from memory).
func (x *executor) restoreOne(ctx context.Context, key string) restoreOutcome {
	x.mu.Lock()
	restored, unvalidated := x.restored[key], x.unvalidated[key]
	x.mu.Unlock()
	switch {
	case restored:
		return restoreOutcome{restored: true, did: true}
	case unvalidated:
		return restoreOutcome{why: "the alias came back but its validation failed"}
	}
	ps, ok := x.aliasStep(key)
	if !ok {
		return restoreOutcome{why: "no UPDATE_ALIAS in the plan"}
	}
	p, b, perr := x.params(ps)
	if perr != nil {
		return restoreOutcome{why: "no published version"}
	}
	if b.BlueVersion == "" {
		return restoreOutcome{why: "a new alias has nothing to restore"}
	}
	serves, onBlue, found, rerr := x.aliasState(p, b.BlueVersion)
	switch {
	case rerr != nil:
		return restoreOutcome{why: "the alias could not be read"}
	case !serves && !onBlue:
		return restoreOutcome{why: fmt.Sprintf("the alias serves version %s, neither the published %s nor the previous %s: someone moved it", found, p.Version, b.BlueVersion)}
	case !serves:
		return restoreOutcome{restored: true} // nothing moved or already back: nothing to restore
	}
	box := &causeBox{}
	rolledBack, err := x.timedRestore(func() (bool, error) { return x.kit.Alias.RestoreAfterResolvedMove(ctx, p, b, box) })
	switch {
	case rolledBack && err == error(box):
		x.mu.Lock()
		x.restored[key] = true
		x.mu.Unlock()
		return restoreOutcome{restored: true, did: true}
	case rolledBack:
		return restoreOutcome{why: "the alias came back but its validation failed", cause: err}
	}
	return restoreOutcome{why: "the restore failed", cause: err}
}

func (x *executor) aliasStep(key string) (PlanStep, bool) {
	for _, ps := range x.plan.Steps {
		if ps.Kind == model.StepUpdateAlias && ps.Function == key {
			return ps, true
		}
	}
	return PlanStep{}, false
}

// aliasState reads the alias: serves says it still routes (part of) its traffic to the
// version this run published (even as the additional version of a split alias whose main
// version is the blue one); onBlue says it serves only the previous version.
func (x *executor) aliasState(p alias.Params, blue string) (serves, onBlue bool, found string, err error) {
	out, err := x.r.d.Clients.reader().GetAlias(x.ctx, &lambda.GetAliasInput{FunctionName: aws.String(p.Function), Name: aws.String(p.Alias)})
	if err != nil {
		return false, false, "", err
	}
	var extra map[string]float64
	if out.RoutingConfig != nil {
		extra = out.RoutingConfig.AdditionalVersionWeights
	}
	found = aws.ToString(out.FunctionVersion)
	if found == p.Version {
		return true, false, found, nil
	}
	if _, has := extra[p.Version]; has {
		return true, false, found, nil
	}
	return false, found == blue && len(extra) == 0, found, nil
}

// stepNotApplied says whether the failure of the step lets the operation close
// ROLLED_BACK (decided by Nico: the question is whether the effect reaches traffic, the
// API or the triggers, not whether something was applied).
//
//   - engine.ErrNotApplied (a verify read AWS), or the step FAILED with an error of the
//     CALL itself (AWS rejected the request), or no step failed: nothing was applied.
//   - UPDATE_CODE, UPDATE_PUBLISHED_CONFIG and PUBLISH_VERSION applied and then failed a
//     check or a wait (ErrLatestMismatch, ErrPublishedMismatch, ErrUpdateFailed): the
//     change is in $LATEST or in an unpublished version. In a normal rollback those steps
//     are already CONFIRMED before the alias moves and $LATEST is not reverted (SPEC), so
//     this closes ROLLED_BACK too, UNLESS a trigger or route of the plan points at $LATEST
//     (without a qualifier): then it blocks. The next deploy does not read the changed
//     $LATEST as drift (TestNextDeployAfterARolledBackOne...).
//   - CREATE_FUNCTION that was created and failed afterwards (ErrCreateFailed): an orphan
//     function outside the baseline: blocks.
//   - Provisioned concurrency put and not READY (ErrProvisionedFailed/Timeout): still
//     ROLLED_BACK, asked for by Nico and parity with the default deploy (bluegreen.go rolls
//     the alias back); the provisioned configuration stays as left. Reserved concurrency,
//     tags and async invoke are one call each with no wait after it (steps/runtime), so a
//     FAILED there is a rejection of the call.
//   - A step INTENT or UNKNOWN, and a multi-call step (RECONCILE_HTTP_API, SYNC_TRIGGERS,
//     ENSURE_IAM) that FAILED without a verify: not known, it blocks.
func (x *executor) stepNotApplied(err error) bool {
	row := x.failedRow
	if row == nil || row.Status == model.StepConfirmed {
		return true
	}
	if row.Status != model.StepFailed {
		return false
	}
	switch row.Kind {
	case model.StepReconcileHTTPAPI, model.StepSyncTriggers, model.StepEnsureIAM:
		// A throttle that ran out its retries in the middle of a multi-call step: some of its calls may have
		// applied and a later one was refused. That is a real partial state, not a definite rejection.
		if telemetry.ClassifyError(err) == telemetry.ClassThrottle {
			return false
		}
	}
	if errors.Is(err, engine.ErrNotApplied) {
		return true
	}
	if errors.Is(err, lifecycle.ErrCreateFailed) {
		return false
	}
	for _, after := range []error{lambdasteps.ErrLatestMismatch, lambdasteps.ErrPublishedMismatch, lambdasteps.ErrUpdateFailed} {
		if errors.Is(err, after) {
			return !x.latestIsReferenced()
		}
	}
	switch row.Kind {
	case model.StepReconcileHTTPAPI, model.StepSyncTriggers, model.StepEnsureIAM:
		return false
	}
	return true
}

// latestIsReferenced reports whether anything delivers events to a function of the plan
// WITHOUT an alias qualifier (to $LATEST), so that restoring the aliases would leave the
// code that was applied and not reverted receiving them. It reads the REAL event source
// mappings of every function that remains (the lister X5 uses: Clients.Lifecycle) and
// refuses on any whose FunctionArn has no qualifier; the triggers of the plan are a
// complement. If the mappings cannot be read the answer is yes (it blocks).
//
// Residual limits, not covered: EventBridge rules (the Kit has no reverse lookup from a
// function to its rules), direct invocations by ARN without a qualifier, S3, SNS and
// other sources, and the routes of the HTTP API.
func (x *executor) latestIsReferenced() bool {
	for _, ps := range x.plan.Steps {
		if t := ps.Spec.Triggers; t != nil && (t.Alias == "" || t.AliasARN == "") {
			return true
		}
	}
	lister := x.r.d.Clients.Lifecycle
	if lister == nil {
		return true
	}
	for _, f := range x.plan.Functions {
		if f.Class == model.ClassDelete || f.Name == "" {
			continue
		}
		var marker *string
		for {
			out, err := lister.ListEventSourceMappings(x.ctx, &lambda.ListEventSourceMappingsInput{FunctionName: aws.String(f.Name), Marker: marker})
			if err != nil {
				return true
			}
			for _, m := range out.EventSourceMappings {
				if arn := aws.ToString(m.FunctionArn); arn != "" && strings.Count(arn, ":") < 7 {
					return true // arn:aws:lambda:region:account:function:name has 6 colons: no qualifier
				}
			}
			if marker = out.NextMarker; marker == nil || *marker == "" {
				break
			}
		}
	}
	return false
}

// fail blocks the operation for err and returns the Result with *BlockedError.
func (x *executor) fail(err error) (*Result, error) {
	if res, ok, yerr := x.yieldOnInterrupt(err); ok {
		return res, yerr
	}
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
	if berr := recover.Block(bctx, x.r.d.Store, x.s.Lease, recover.BlockInput{OpID: x.opID, Reason: reason, Step: step, Detail: blockDetailOf(cause)}); berr != nil {
		telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeFailed, BlockReason: reason, BlockStep: step})
		res.BlockReason, res.BlockStep = reason, step // what it would have written
		return res, errors.Join(cause, fmt.Errorf("run: could not write the block (%s): %w", reason, berr))
	}
	telemetry.Event(x.s.Ctx, telemetry.EventBlocked)
	telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeBlocked, BlockReason: reason, BlockStep: step})
	res.Status, res.BlockReason, res.BlockStep = model.OpBlocked, reason, step
	return res, &BlockedError{OpID: x.opID, Reason: reason, Cause: cause}
}

// isPlainThrottle: err is a throttle that did not come out of an engine step (a read that gave up).
func isPlainThrottle(err error) bool {
	var sf *engine.StepFailedError
	var un *engine.UnknownError
	var we *engine.WriteError
	if errors.As(err, &sf) || errors.As(err, &un) || errors.As(err, &we) || errors.Is(err, engine.ErrWriteRetriesExhausted) {
		return false
	}
	return ratelimit.IsThrottle(err)
}

// noteLaneCause remembers why the lane of a function failed (the first cause wins).
func (x *executor) noteLaneCause(key string, err error) {
	if err == nil || key == "" {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.laneCauses == nil {
		x.laneCauses = map[string]error{}
	}
	if _, ok := x.laneCauses[key]; !ok {
		x.laneCauses[key] = err
	}
}

// laneCauseText is the bounded, single line form of an error that goes to the ledger: its class and its
// message (AWS error text and our own wrapping, never a payload), at most 200 bytes.
func laneCauseText(err error) string {
	msg := strings.Join(strings.Fields(err.Error()), " ")
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return telemetry.ClassifyError(err) + ": " + msg
}

// recordLaneCauses writes, once, the cause of every failed lane into its FUNCTION row (FailureCause) so
// `status` can say why, not only telemetry. A serial run has one lane: the function of the failing row.
// Best effort: a lane that cannot be written (lost lease, throttled store) is only a warning; nothing
// decides on this field.
func (x *executor) recordLaneCauses(err error) {
	x.mu.Lock()
	if x.causesDone {
		x.mu.Unlock()
		return
	}
	x.causesDone = true
	x.mu.Unlock()
	if !x.parallel && x.failedRow != nil && x.failedRow.Function != "" {
		for _, f := range x.plan.Functions {
			if f.Name == x.failedRow.Function {
				x.noteLaneCause(f.Key, err)
			}
		}
	}
	if x.failedRow != nil && x.failedRow.Function == "" && x.failedRow.Status == model.StepFailed {
		// A global step (SYNC_TRIGGERS, RECONCILE_HTTP_API, ENSURE_IAM) belongs to no lane: its cause goes in its own row.
		x.recordStepCause(*x.failedRow, err)
	}
	x.mu.Lock()
	causes := maps.Clone(x.laneCauses)
	x.mu.Unlock()
	for _, key := range slices.Sorted(maps.Keys(causes)) {
		row, gerr := x.r.d.Store.GetFunction(x.ctx, x.s.PK, x.opID, key)
		if gerr != nil {
			x.warn(fmt.Sprintf("the failure cause of %q was not recorded: %v", key, gerr))
			continue
		}
		w := store.UpdateRow(model.Key{PK: x.s.PK, SK: model.FunctionSK(x.opID, key)}, row.Revision,
			[]store.Change{store.Set("failureCause", laneCauseText(causes[key]))})
		if _, werr := retryWrite(x.ctx, x.r.clk, func() (store.WriteInfo, error) { return x.s.Lease.TransactInfo(x.ctx, w) }); werr != nil {
			x.warn(fmt.Sprintf("the failure cause of %q was not recorded: %v", key, werr))
		}
	}
}

// recordStepCause writes FailureCause into the FAILED row of a global step (best effort, like recordLaneCauses).
func (x *executor) recordStepCause(row model.Step, err error) {
	n := stepSeq(row)
	cur, gerr := x.r.d.Store.GetStep(x.ctx, x.s.PK, x.opID, n)
	if gerr != nil {
		x.warn(fmt.Sprintf("the failure cause of step %d was not recorded: %v", n, gerr))
		return
	}
	w := store.UpdateRow(model.Key{PK: x.s.PK, SK: row.SK}, cur.Revision, []store.Change{store.Set("failureCause", laneCauseText(err))})
	if _, werr := retryWrite(x.ctx, x.r.clk, func() (store.WriteInfo, error) { return x.s.Lease.TransactInfo(x.ctx, w) }); werr != nil {
		x.warn(fmt.Sprintf("the failure cause of step %d was not recorded: %v", n, werr))
	}
}

// annotateRollback tells the outcome what keeps serving after the rollback and how much traffic the new version had when it failed.
func (x *executor) annotateRollback(key string, b alias.Baseline, cause error) {
	x.mu.Lock()
	percent := x.lastMove[key].GreenPercent
	x.mu.Unlock()
	var hc *alias.HealthcheckError
	var val *alias.ValidationError
	switch {
	case errors.As(cause, &hc):
		hc.LiveVersion, hc.Percent = b.BlueVersion, percent
	case errors.As(cause, &val):
		val.LiveVersion, val.Percent = b.BlueVersion, percent
	}
}

// unmeasuredConsequence says what a function whose traffic could not be measured gets from the plan that runs: a direct release
// keeps its watch only when the plan has one (dev and feature have none by default, a safe deploy turns it on), and is otherwise
// judged by the healthcheck pings alone.
func unmeasuredConsequence(r *strategy.Rollout) string {
	switch {
	case r == nil:
		return "the release goes on"
	case r.Strategy != config.StrategyDirect:
		return "it is judged by the healthcheck and the errors of each stage, like any function with little traffic"
	case r.Watch > 0:
		return fmt.Sprintf("the direct release keeps its %s watch", r.Watch)
	default:
		return "the direct release has no watch: only the final healthcheck pings judge it"
	}
}

// noteSecretsSynced keeps what the SYNC_SECRETS step wrote, to warn that it stays if the run does not complete. A repeat
// that found nothing to change (a resume) does not replace the versions of the run that wrote.
func (x *executor) noteSecretsSynced(raw string) {
	res, ok := secretsync.ParseResult(raw)
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.secretsResult == nil || ok {
		x.secretsResult = &secretsync.Result{}
		if ok {
			*x.secretsResult = res
		}
	}
}
