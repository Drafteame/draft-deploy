package run

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// BaselineLostError: a function's alias baseline (BlueVersion and traffic class) was not recorded
// and the ledger shows an alias already moved, so it cannot be known any more. It is never
// recomputed (it would read the alias after the move): a person decides (rollback, adopt).
type BaselineLostError struct{ Function string }

func (e *BaselineLostError) Error() string {
	return fmt.Sprintf("run: the alias baseline of %q was not recorded and an alias already moved: it cannot be rebuilt", e.Function)
}

// ResumeConflictError: AWS holds something that is not what the package asks and that the operation did
// not create (a function that exists with other code or settings where the plan creates one). It is
// drift: the same family as an alias that is not where the baseline says.
type ResumeConflictError struct {
	Function string
	What     string
}

func (e *ResumeConflictError) Error() string {
	return fmt.Sprintf("run: %q %s", e.Function, e.What)
}

// Is makes errors.Is(err, alias.ErrAliasDrift) true, so it blocks as DRIFT.
func (e *ResumeConflictError) Is(t error) bool { return t == alias.ErrAliasDrift }

// executeResume is Execute for a resumed operation (see Resume). It is the executor of G1-B with
// what a second pass must change:
//
//   - the alias baselines are the ones of the FUNCTION rows, never recomputed (ReadAliasBaseline);
//     only a function whose baseline was never recorded, with no alias moved in the ledger, gets one
//     now and persists it;
//   - a step whose change AWS verifiably has (UPDATE_CODE, UPDATE_PUBLISHED_CONFIG, CREATE_FUNCTION)
//     is not sent again; PUBLISH_VERSION reuses the version it already made (X3);
//   - an alias that already moved continues from where it is (resumeUpdateAlias), and the
//     validations run again (X5 and X8 only go on after a validation of this operation);
//   - once the ledger shows the service validation started, the steps before it are not repeated: the
//     executor orders them before it, so they were CONFIRMED, and X5 refuses a delete behind a ledger
//     where a step came after the validation;
//   - a baseline of the next generation that an earlier attempt already stored is adopted when AWS still
//     matches it, never written again (baseline.Put is write-once).
func (x *executor) executeResume() (*Result, error) {
	rows, err := x.r.d.Store.ListSteps(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return x.fail(fmt.Errorf("resume: read the ledger: %w", err))
	}
	validating := slices.ContainsFunc(rows, func(r model.Step) bool { return r.Kind == model.StepValidateService })
	if err := x.checkLedger(rows); err != nil {
		var nc *LedgerNotCleanError
		errors.As(err, &nc)
		return x.block(blockReasonOf(err), nc.Step, err)
	}
	if err := x.startResume(rows, validating); err != nil {
		var lost *BaselineLostError
		if errors.As(err, &lost) {
			return x.block(model.BlockManualIntervention, 0, err) // a person decides: rollback or adopt
		}
		var restored *RestoredLedgerError
		if errors.As(err, &restored) {
			return x.block(model.BlockManualIntervention, restored.Step, err) // rollback or adopt, never forward
		}
		return x.fail(err)
	}
	if !validating && x.r.in.Resolved != nil && x.r.in.Resolved.Strategy != config.StrategyDirect {
		pre, lanes, tail := x.splitPlan()
		rp, err := x.rolloutPlan(lanes)
		if err != nil {
			return x.fail(err)
		}
		if rp != nil && rp.Strategy != config.StrategyDirect {
			return x.resumeStaged(pre, lanes, tail, rp)
		}
		// Degraded to direct (every function is low traffic): the sequential path below, as before.
	}
	skip := validating
	for _, ps := range x.plan.Steps {
		if err := x.ctx.Err(); err != nil {
			return x.fail(err)
		}
		if skip {
			if ps.Kind != model.StepValidateService {
				continue
			}
			skip = false
			if x.validationComplete(rows) {
				continue
			}
		}
		if err := x.enterPhase(ps.Kind); err != nil {
			return x.fail(err)
		}
		if err := x.resumeStep(ps, validating); err != nil {
			return x.failStep(err)
		}
	}
	if skip {
		return x.fail(errors.New("resume: the ledger shows a service validation but the plan has none"))
	}
	if err := x.ctx.Err(); err != nil {
		return x.fail(err)
	}
	x.applyLogRetention()
	x.prune()
	x.pruneSecrets()
	return x.closeResume()
}

// LedgerNotCleanError: the plan deletes functions (or removes stale triggers) and the ledger has a step that
// ended FAILED. X5 and X8 delete only behind a ledger where every step is CONFIRMED, so the operation cannot be
// finished forward; it is refused BEFORE any step runs (a replay would reach the delete, be refused there and
// restore the aliases of a deploy that had been validated).
type LedgerNotCleanError struct {
	Step int64 // the first FAILED step
}

func (e *LedgerNotCleanError) Error() string {
	return fmt.Sprintf("run: step %d of the ledger ended FAILED and the plan deletes functions or removes triggers, which X5 and X8 do only behind a ledger "+
		"where every step is CONFIRMED: this operation cannot be continued. Use `rollback`, or `adopt` after checking AWS", e.Step)
}

// Is makes errors.Is(err, lifecycle.ErrLedgerNotClean) true: a check refused (CHECK_FAILED).
func (e *LedgerNotCleanError) Is(t error) bool { return t == lifecycle.ErrLedgerNotClean }

// checkLedger refuses, before anything runs, a plan whose delete the ledger already forbids.
func (x *executor) checkLedger(rows []model.Step) error {
	if !x.needsValidation() {
		return nil
	}
	for _, r := range rows {
		if r.Status == model.StepFailed {
			return &LedgerNotCleanError{Step: stepSeq(r)}
		}
	}
	return nil
}

// startResume is start for a resumed operation: it loads what the first run recorded and moves the OP
// to RUNNING in the phase of the first step that will run.
func (x *executor) startResume(rows []model.Step, validating bool) error {
	if err := x.checkPlan(); err != nil {
		return err
	}
	computed := map[string]alias.Baseline{}
	for _, ps := range x.plan.Steps {
		if ps.Spec.Alias == nil {
			continue
		}
		if _, done := x.baselines[ps.Function]; done {
			continue
		}
		if x.classOf(ps.Function) == model.ClassCreate {
			x.baselines[ps.Function] = alias.Baseline{} // a new alias: nothing to roll back to
			continue
		}
		b, err := ReadAliasBaseline(x.ctx, x.r.d.Store, x.s.PK, x.opID, ps.Function)
		if err != nil {
			return err
		}
		if b.BlueVersion != "" {
			x.baselines[ps.Function] = b
			telemetry.SetFunctionPrevious(x.ctx, ps.Spec.Alias.Function, b.BlueVersion)
			continue
		}
		// Not recorded. The baseline is persisted BEFORE the first alias moves, and resumePlan has already refused a function
		// whose alias moved in the ledger, so here the alias is where it was and it can still be read.
		if x.kit.Alias == nil {
			return &MissingClientError{Kind: ps.Kind, Client: "Lambda invoker and CloudWatch"}
		}
		nb, err := x.kit.Alias.Baseline(x.ctx, *ps.Spec.Alias)
		if err != nil {
			return err
		}
		computed[ps.Function], x.baselines[ps.Function] = nb, nb
		telemetry.SetFunctionPrevious(x.ctx, ps.Spec.Alias.Function, nb.BlueVersion)
	}
	if len(computed) > 0 {
		all := x.baselines
		x.baselines = computed
		err := x.persistBaselines() // only the new ones: the others are written and never overwritten
		x.baselines = all
		if err != nil {
			return err
		}
	}
	phase := x.firstPhase()
	if validating {
		if err := x.checkRolloutProven(rows); err != nil {
			return err
		}
		x.adoptRolledOut(rows)
		phase = model.PhaseValidatingService
	}
	return x.writeOp(model.OpRunning, phase)
}

// classOf is the class of a function of the plan.
func (x *executor) classOf(key string) model.Classification {
	for _, f := range x.plan.Functions {
		if f.Key == key {
			return f.Class
		}
	}
	return ""
}

// RestoredLedgerError: the ledger shows a service validation, which resume reads as "the rollout is done, go on to
// the validation", but AWS does not show a rollout that is done: an alias is back on its baseline version (or does not
// serve one version only), or a step ended FAILED and was never run again. The forward run's own restore writes exactly
// that (UPDATE_ALIAS back to the previous version, then a VALIDATE_SERVICE that passes), so a resume that skipped to the
// validation would close SUCCEEDED having deployed nothing. Nothing is written: a person uses `rollback` or `adopt`.
type RestoredLedgerError struct {
	Step   int64 // the FAILED step that was never run again; 0 when the evidence is an alias
	Detail string
}

func (e *RestoredLedgerError) Error() string {
	return "run: the ledger shows a restored alias or a failed step that never ran again (" + e.Detail + "), so the deploy did not finish and resume " +
		"will not skip to the validation: use `draft-deploy rollback`, or `draft-deploy adopt` after checking AWS; never run the deploy forward again from this ledger"
}

// checkRolloutProven is the condition for skipping the steps before the service validation: AWS proves the rollout is
// there. (1) for every function the plan moves an alias for, the ledger has a CONFIRMED PUBLISH_VERSION (the last one
// is the version this operation published; the restore never writes one) and the alias has no weights and
// serves exactly that version, which is not its baseline version; (2) no step before the validation ended FAILED
// without a later CONFIRMED row of the same kind and function (a row the resume itself closed FAILED without reading
// AWS, "superseded", is run again and so is followed by one; PREFLIGHT, VALIDATE_STAGE and VALIDATE_SERVICE are
// exempt: resume runs them again behind their own FAILED row).
func (x *executor) checkRolloutProven(rows []model.Step) error {
	for i, r := range rows {
		if r.Status != model.StepFailed {
			continue
		}
		switch r.Kind {
		case model.StepPreflight, model.StepValidateStage, model.StepValidateService:
			continue
		}
		reran := slices.ContainsFunc(rows[i+1:], func(n model.Step) bool {
			return n.Kind == r.Kind && n.Function == r.Function && n.Status == model.StepConfirmed
		})
		if !reran {
			return &RestoredLedgerError{Step: stepSeq(r), Detail: fmt.Sprintf("step %d %s ended FAILED", stepSeq(r), r.Kind)}
		}
	}
	for _, ps := range x.plan.Steps {
		if ps.Kind != model.StepUpdateAlias {
			continue
		}
		want, ok := publishedVersions(rows, x.nameOf(ps.Function))
		if !ok {
			return &RestoredLedgerError{Detail: fmt.Sprintf("the ledger has no CONFIRMED PUBLISH_VERSION for %q, so the version the alias must serve is unknown", ps.Function)}
		}
		cur, err := x.readAlias(x.nameOf(ps.Function))
		if err != nil {
			return fmt.Errorf("resume: read the alias of %q: %w", ps.Function, err)
		}
		// A missing alias fails the equality (want is never empty); the baseline check is kept in case a reused publish made the baseline version.
		if b := x.baselines[ps.Function]; len(cur.weights) > 0 || cur.version != want || cur.version == b.BlueVersion {
			return &RestoredLedgerError{Detail: fmt.Sprintf("alias of %q serves %q (weights %v), not the version %q this operation published", ps.Function, cur.version, cur.weights, want)}
		}
	}
	return nil
}

// publishedVersions is the version this operation published for a function: the result of its LAST CONFIRMED
// PUBLISH_VERSION row (a reused publish leaves its row too). The restore never writes one, so it cannot fake it.
func publishedVersions(rows []model.Step, function string) (string, bool) {
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		if r.Kind != model.StepPublishVersion || r.Status != model.StepConfirmed || r.Function != function {
			continue
		}
		if v, err := lambdasteps.VersionOf(r.Result); err == nil {
			return v, true
		}
	}
	return "", false
}

// adoptRolledOut is what the steps before the validation leave in memory, rebuilt from the ledger when the
// validation already started: the version each function's alias serves is the one this operation
// published (its PUBLISH_VERSION result, checked against AWS by checkRolloutProven), and the alias moved (so a failure restores it).
func (x *executor) adoptRolledOut(rows []model.Step) {
	for _, ps := range x.plan.Steps {
		if ps.Kind != model.StepUpdateAlias {
			continue
		}
		v, ok := publishedVersions(rows, x.nameOf(ps.Function))
		if !ok {
			continue // checkRolloutProven refused this before
		}
		x.versions[ps.Function] = v
		x.markAttempt(ps.Function)
	}
}

// validationComplete: every function the service validation covers has a CONFIRMED VALIDATE_SERVICE
// with a passed healthcheck in the ledger, so it is not run again.
func (x *executor) validationComplete(rows []model.Step) bool {
	passed := map[string]bool{}
	for _, r := range rows {
		if r.Kind == model.StepValidateService && r.Status == model.StepConfirmed && validationPassedResult(r.Result) {
			passed[r.Function] = true
		}
	}
	set := x.validationSet()
	if len(set) == 0 {
		return true
	}
	for _, kp := range set {
		if !passed[kp.p.Function] {
			return false
		}
	}
	x.validatedPassed = len(passed) > 0
	return true
}

func validationPassedResult(result string) bool {
	var r struct {
		Healthcheck string `json:"healthcheck"`
	}
	return json.Unmarshal([]byte(result), &r) == nil && r.Healthcheck == "passed"
}

// resumeStep runs one planned step of a resumed operation.
func (x *executor) resumeStep(ps PlanStep, validating bool) error {
	k := x.kit
	switch ps.Kind {
	case model.StepCreateFunction:
		return x.resumeCreate(ps)
	case model.StepUpdateCode:
		if done, err := x.alreadyApplied(k.Lambda.VerifyCode(*ps.Spec.Code)); done || err != nil {
			return err
		}
	case model.StepUpdatePublishedConfig:
		if done, err := x.alreadyApplied(k.Lambda.VerifySettings(*ps.Spec.Settings)); done || err != nil {
			return err
		}
	case model.StepUpdateAlias:
		return x.resumeUpdateAlias(ps)
	case model.StepPreflight, model.StepValidateStage, model.StepValidateService:
		// The alias controller (X6) has no retry flag: the engine lets the FIRST step of a resume run again behind its own FAILED
		// row when it has no effect and is of the same kind (engine.AllowAfterFailed, spent by the first Run).
		// The permission is per lane. A step of a function names its lane; the aggregate VALIDATE_SERVICE (no function) writes one
		// row per function, so every lane gets its own permission from the same context. It is given only when the ledger already shows the validation
		// (the steps before it are skipped, so this is the first step of every lane in this resume: the engine refuses the permission
		// for a lane that already ran) and it is honored only where that lane's last row is a FAILED step of the same kind.
		if last, ok := x.kit.Engine.LastOf(ps.Function); (ps.Function == "" && validating) || (ok && last.Status == model.StepFailed && last.Kind == ps.Kind) {
			old := x.ctx
			x.ctx = engine.AllowAfterFailed(old)
			defer func() { x.ctx = old }()
		}
	case model.StepUpdateUnpublishedField:
		// runtimeField sends its specs straight to the engine, not through the Kit's steps: the retry flag goes on the first one.
		if x.kit.retry.takeLane(ps.Function) && len(ps.Spec.Runtime) > 0 {
			ps.Spec.Runtime = slices.Clone(ps.Spec.Runtime)
			ps.Spec.Runtime[0].AfterFailed = true
		}
	}
	return x.step(ps)
}

// alreadyApplied reads AWS: true means the change is there and the step is not sent. A read that cannot
// decide (a function that is still updating) is an error: it is never read as "not applied".
func (x *executor) alreadyApplied(verify engine.VerifyFunc) (bool, error) {
	applied, _, err := verify(x.ctx)
	if err != nil {
		return false, fmt.Errorf("%w: %w", engine.ErrIndeterminate, err)
	}
	return applied, nil
}

// resumeCreate: a function the operation already created is left as it is (CREATE_FUNCTION would fail
// with a conflict); one that exists with something else is drift; one that does not exist is created.
func (x *executor) resumeCreate(ps PlanStep) error {
	in := *ps.Spec.Create
	done, err := x.alreadyApplied(x.kit.Lifecycle.VerifyCreate(in)) // X5's strict verifier
	if err != nil {
		return err
	}
	if done {
		_, err := x.kit.Revisions.Observe(x.ctx, in.Name)
		return err
	}
	if _, gerr := x.r.d.Clients.reader().GetFunction(x.ctx, &lambda.GetFunctionInput{FunctionName: aws.String(in.Name)}); gerr == nil {
		return &ResumeConflictError{Function: in.Name, What: "exists and is not what the package asks to create"}
	} else if telemetry.ClassifyError(gerr) != telemetry.ClassNotFound {
		return gerr
	}
	return x.step(ps)
}

type aliasNow struct {
	exists  bool
	version string
	weights map[string]float64
}

func (x *executor) readAlias(name string) (aliasNow, error) {
	out, err := x.r.d.Clients.reader().GetAlias(x.ctx, &lambda.GetAliasInput{FunctionName: aws.String(name), Name: aws.String(x.r.in.Alias)})
	if err != nil {
		if telemetry.ClassifyError(err) == telemetry.ClassNotFound {
			return aliasNow{}, nil
		}
		return aliasNow{}, err
	}
	cur := aliasNow{exists: true, version: aws.ToString(out.FunctionVersion)}
	if out.RoutingConfig != nil {
		cur.weights = out.RoutingConfig.AdditionalVersionWeights
	}
	return cur, nil
}

// resumeUpdateAlias is updateAlias for an alias that may already be on its way: the moves that are
// done are not repeated (X6 refuses a move whose From is no longer live), the stage that is current is
// validated again, and the rest goes as in the first run.
func (x *executor) resumeUpdateAlias(ps PlanStep) error {
	p, b, err := x.params(ps)
	if err != nil {
		return err
	}
	cur, err := x.readAlias(p.Function)
	if err != nil {
		return err
	}
	green := 0.0 // percent of traffic on the new version now
	switch {
	case !cur.exists || (b.BlueVersion != "" && cur.version == b.BlueVersion && len(cur.weights) == 0):
		return x.updateAlias(ps) // not moved
	case cur.version == p.Version && len(cur.weights) == 0:
		x.markAttempt(ps.Function) // already on the new version: nothing to move
		return nil
	case cur.version == p.Version && b.BlueVersion != "" && len(cur.weights) == 1:
		green = 100 - 100*cur.weights[b.BlueVersion]
	default:
		return fmt.Errorf("%w: alias %s of %q serves %s (%v), neither the baseline version %q nor the published %q", alias.ErrAliasDrift, x.r.in.Alias, p.Function, cur.version, cur.weights, b.BlueVersion, p.Version)
	}
	x.markAttempt(ps.Function)
	cfg := x.r.in.rolloutPolicy()
	move := func(percent int) error {
		m := alias.Move{Function: p.Function, Alias: p.Alias, Version: p.Version, GreenPercent: percent, From: b.BlueVersion, NoHealthcheck: !p.Health.Enabled}
		if percent < 100 {
			m.Blue = b.BlueVersion
		}
		x.lastMove[ps.Function] = m
		_, merr := x.kit.Alias.MoveAlias(x.ctx, m)
		return merr
	}
	if p.Strategy == deployer.RolloutStrategyDirect {
		return x.rollbackIfMoved(ps.Function, p, b, move(100))
	}
	for _, percent := range cfg.Steps {
		if percent == 100 {
			break
		}
		switch {
		case float64(percent) < green-1e-9:
			continue // behind the alias: done
		case math.Abs(float64(percent)-green) < 1e-9:
			// The alias is at this stage: validate it again before going on.
		default:
			if err := move(percent); err != nil {
				return x.rollbackIfMoved(ps.Function, p, b, err)
			}
		}
		if err := x.validateAt(p, b, int64(percent), false, cfg.Interval); err != nil {
			return x.rollbackIfMoved(ps.Function, p, b, err)
		}
	}
	return x.rollbackIfMoved(ps.Function, p, b, move(100))
}

// closeResume is closeWith for a forward operation that was resumed. The only difference is the
// baseline: one that an earlier attempt stored for this generation (it died before the close) is
// adopted, when AWS still matches it, instead of written again.
func (x *executor) closeResume() (*Result, error) {
	final, err := x.observeFinal(true)
	if err != nil {
		return x.fail(fmt.Errorf("observing AWS after the steps: %w", err))
	}
	if err := x.checkFinal(final, true); err != nil {
		return x.fail(err)
	}
	for _, f := range x.plan.Functions { // deleted: gone from AWS, so gone from the baseline
		if fs := final.Functions[f.Key]; f.Class == model.ClassDelete && !fs.Exists {
			delete(final.Functions, f.Key)
		}
	}
	final, err = x.carryRest(final)
	if err != nil {
		return x.fail(err)
	}
	op, err := x.r.d.Store.GetOp(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return x.fail(fmt.Errorf("run: read OP before closing: %w", err))
	}
	next := op.BaseGeneration + 1
	// contract-13: the key is content-addressed, so a baseline an earlier attempt stored before dying is
	// the same key when the content is the same and harmless garbage otherwise: a plain Put.
	ref, err := x.r.d.Baseline.Put(x.ctx, x.r.in.Service, x.r.in.Stage, next, final)
	if err != nil {
		return x.fail(fmt.Errorf("run: write the baseline of generation %d: %w", next, err))
	}
	if x.s.renewer != nil {
		x.s.renewer.Stop() // the close releases the lease
	}
	cin := store.CloseInput{
		PK: x.s.PK, OpID: x.opID, OpRevision: op.Revision, Fence: x.s.Lease.Fence(), BaseGeneration: op.BaseGeneration,
		Baseline: ref, Direction: model.DirectionForward, ClosedAt: x.r.clk.Now(),
	}
	_, err = retryWrite(x.ctx, x.r.clk, func() (store.WriteInfo, error) { return store.WriteInfo{}, x.r.d.Store.Close(x.ctx, cin) })
	if err != nil {
		return x.fail(fmt.Errorf("run: close the operation: %w", err))
	}
	telemetry.UpdateRun(x.s.Ctx, telemetry.RunInfo{ClosedGeneration: next})
	res := x.result()
	res.ClosedGeneration = next
	telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeSucceeded})
	res.Status = model.OpSucceeded
	return res, nil
}
