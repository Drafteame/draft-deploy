package run

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// A code-only deploy runs every step through the Kit, closes SUCCEEDED, moves the
// service to generation + 1 with a new baseline and releases the lease.
func TestExecuteCodeOnlyClosesAndReleases(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	oldVersion := e.aliasVersion(t, "a")
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	s, res, err := execute(t, e, in)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != model.OpSucceeded || res.ClosedGeneration != 2 {
		t.Fatalf("result = %+v", res)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	if st.Availability != model.AvailabilityAvailable || st.Generation != 2 || st.ActiveOperationID != "" || st.LeaseOwner != "" {
		t.Fatalf("state = %+v", st)
	}
	op, _ := e.store.GetOp(t.Context(), rPK, res.OpID)
	if op.Status != model.OpSucceeded || op.ClosedGeneration != 2 || op.Phase != model.PhaseDone {
		t.Fatalf("op = %+v", op)
	}
	rows := e.steps(t, res.OpID)
	requireKinds(t, stepKinds(rows), []model.StepKind{
		model.StepUpdateCode, model.StepPublishVersion, model.StepPreflight,
		model.StepUpdateAlias, model.StepValidateStage, // 50%
		model.StepUpdateAlias, model.StepValidateStage, model.StepValidateService, // 100% and the bake
	})
	requireAllConfirmed(t, rows)
	if v := e.aliasVersion(t, "a"); v == oldVersion || v == "" {
		t.Fatalf("alias still on %q", v)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, 2, st.BaselineSHA256)
	if err != nil {
		t.Fatalf("baseline of generation 2: %v", err)
	}
	if got := doc.Snapshot.Functions["a"].Published.RevisionID; got == "" {
		t.Fatal("the new baseline carries no RevisionId")
	}
	_ = s
}

// A failure writes the block with the step that failed and returns the typed
// error; the service stays BLOCKED, with the lease held (R2 takes the turn).
func TestExecuteFailedStepBlocksWithReasonAndStep(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	// The healthcheck of the new version fails: PREFLIGHT FAILED, the alias never moved.
	e.failHealth("a", "2")
	_, res, err := execute(t, e, in)
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockCheckFailed {
		t.Fatalf("err = %v", err)
	}
	if res.Status != model.OpBlocked || res.BlockReason != model.BlockCheckFailed || res.BlockStep == 0 {
		t.Fatalf("result = %+v", res)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	op, _ := e.store.GetOp(t.Context(), rPK, res.OpID)
	if st.Availability != model.AvailabilityBlocked || op.Status != model.OpBlocked || op.BlockReason != model.BlockCheckFailed || op.BlockedStep != res.BlockStep {
		t.Fatalf("state = %+v op = %+v", st, op)
	}
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("the alias moved to %q after a failed preflight", v)
	}
}

// A new function is created, its RevisionId is read (X7 needs it for the publish),
// published, rolled out to a new alias and baselined; an unchanged one is left alone.
func TestExecuteCreateFunction(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b"})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	rows := e.steps(t, res.OpID)
	requireKinds(t, stepKinds(rows), []model.StepKind{
		model.StepCreateFunction, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateService,
	})
	requireAllConfirmed(t, rows)
	e.names["b"] = rService + "-" + rStage + "-b"
	if v := e.aliasVersion(t, "b"); v == "" {
		t.Fatal("the new function has no alias")
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	doc, err := e.bl.Get(t.Context(), rService, rStage, st.Generation, st.BaselineSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Snapshot.Functions["b"]; !ok || len(doc.Snapshot.Functions) != 2 {
		t.Fatalf("baseline functions = %v", doc.Snapshot.Functions)
	}
}

// Function steps of every class, then the global VALIDATE_SERVICE (one validation
// per function that rolled out, adjacent), nothing in between: X5 and X8 refuse a
// later step that comes after a validation.
func TestExecuteMixedClassesAreValidatedTogetherAtTheEnd(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	cfg := baseConfig()
	cfg["timeout"] = set(30)
	h := e.uploadPkg(i64(1),
		pkgFn{key: "a", code: "code-a2"},
		pkgFn{key: "b", code: "code-b", config: cfg},
		pkgFn{key: "c", code: "code-c"})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	kinds := stepKinds(e.steps(t, res.OpID))
	firstValidate := -1
	for i, k := range kinds {
		switch {
		case k == model.StepValidateService && firstValidate < 0:
			firstValidate = i
		case k != model.StepValidateService && firstValidate >= 0:
			t.Fatalf("step %d (%s) came after the first VALIDATE_SERVICE: %v", i, k, kinds)
		}
	}
	if n := len(kinds) - firstValidate; firstValidate < 0 || n != 3 {
		t.Fatalf("want 3 VALIDATE_SERVICE rows (a, b, c) at the end, got %d: %v", n, kinds)
	}
	requireAllConfirmed(t, e.steps(t, res.OpID))
}

// DELETE_FUNCTION goes after VALIDATE_SERVICE and the function is gone from AWS
// and from the baseline.
func TestExecuteDeleteGoesAfterValidateService(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	kinds := stepKinds(e.steps(t, res.OpID))
	n := len(kinds)
	if kinds[n-1] != model.StepDeleteFunction || kinds[n-2] != model.StepValidateService {
		t.Fatalf("steps = %v", kinds)
	}
	if _, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: ptr(e.names["old"])}); err == nil {
		t.Fatal("the function was not deleted")
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	doc, err := e.bl.Get(t.Context(), rService, rStage, st.Generation, st.BaselineSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Snapshot.Functions["old"]; ok {
		t.Fatal("the deleted function is still in the baseline")
	}
}

// A plan that only deletes rolls nothing out: X5 still needs a CONFIRMED
// VALIDATE_SERVICE with a passed healthcheck, and Execute does not make one up: it
// runs the real healthcheck of the alias of the function that remains.
func TestExecuteDeleteOnlyValidatesTheSurvivorsForReal(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"})
	before := len(e.lam.Invocations(e.names["a"]))
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	rows := e.steps(t, res.OpID)
	requireKinds(t, stepKinds(rows), []model.StepKind{model.StepValidateService, model.StepDeleteFunction})
	if got := rows[0].Result; got != `{"healthcheck":"passed"}` {
		t.Fatalf("VALIDATE_SERVICE result = %s", got)
	}
	if n := len(e.lam.Invocations(e.names["a"])) - before; n == 0 {
		t.Fatal("no healthcheck reached the surviving function: the validation was synthesized")
	}
}

// Deleting needs a passed healthcheck. With none possible the plan is refused
// BEFORE any change (not half way, after the other steps ran).
func TestExecuteDeleteWithoutAHealthcheckIsRefusedBeforeAnyEffect(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.input(h, "x1") // no healthcheck
	in.Strategy = "direct"
	mutating := func() int {
		n := 0
		for _, m := range []string{"UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion", "UpdateAlias", "DeleteFunction"} {
			n += e.lam.CallCount(m)
		}
		return n
	}
	before := mutating()
	_, res, err := execute(t, e, in)
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockUnsupportedChange || !errors.Is(err, ErrUnsupportedPlan) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), Workaround) || strings.Contains(err.Error(), rSecret) {
		t.Fatalf("the message must carry the workaround and no value: %v", err)
	}
	if res.BlockStep != 0 || mutating() != before || len(e.steps(t, res.OpID)) != 0 {
		t.Fatalf("the plan changed something before it was refused: step %d, mutations %d -> %d", res.BlockStep, before, mutating())
	}
}

// Provisioned concurrency lives on the alias and cannot be split: the function
// flips directly (no intermediate stages), the field is set after UPDATE_ALIAS
// (L2's order) and VALIDATE_STAGE waits for it.
func TestExecuteProvisionedConcurrencyFlipsDirectlyThenAppliesTheField(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	rows := e.steps(t, res.OpID)
	// VALIDATE_STAGE is planned and not run: X6 validates stages only for a gradual rollout.
	requireKinds(t, stepKinds(rows), []model.StepKind{
		model.StepUpdateCode, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias,
		model.StepUpdateUnpublishedField, model.StepValidateService,
	})
	requireAllConfirmed(t, rows)
}

// A validation that fails after the alias moved restores the previous version with
// the only step allowed after a FAILED one, validates the service, and the
// operation closes ROLLED_BACK (S5 with the ROLLBACK direction): the service is free
// again at generation + 1, with a baseline that serves the previous version.
func TestExecuteValidationFailureRestoresTheAliasAndClosesRolledBack(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.lam.SetRoller(func() float64 { return 0 }) // the green share gets the invocations
	e.lam.SetInvokeHandler(e.names["a"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version == "2" {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var rb *RolledBackError
	if !errors.As(err, &rb) || res.Status != model.OpRolledBack || res.ClosedGeneration != 2 {
		t.Fatalf("err = %v result %+v", err, res)
	}
	rows := e.steps(t, res.OpID)
	failed := 0
	for _, r := range rows {
		if r.Status == model.StepFailed {
			failed++
			if r.Kind != model.StepValidateStage {
				t.Fatalf("the failed step is %s, want VALIDATE_STAGE", r.Kind)
			}
		}
	}
	if failed != 1 {
		t.Fatalf("failed steps = %d", failed)
	}
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("the alias is on %q, want the previous version 1", v)
	}
	if last := rows[len(rows)-1]; last.Kind != model.StepValidateService || last.Status != model.StepConfirmed {
		t.Fatalf("the rollback was not validated: %+v", last)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	op, _ := e.store.GetOp(t.Context(), rPK, res.OpID)
	if st.Availability != model.AvailabilityAvailable || st.Generation != 2 || op.Status != model.OpRolledBack || op.Direction != model.DirectionRollback || op.Phase != model.PhaseDone {
		t.Fatalf("state %+v op %+v", st, op)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, 2, st.BaselineSHA256)
	if err != nil || servedVersion(doc.Snapshot.Functions["a"]) != "1" {
		t.Fatalf("baseline of the rollback: %v %v", doc.Snapshot.Functions["a"].AliasRouting, err)
	}
	rep := reportOfError(rb, res, "")
	if rep.Result != "ROLLED_BACK" || rep.ExitCode != ExitNotDeployed {
		t.Fatalf("report = %+v", rep)
	}
}

// A call whose answer is lost and whose verification cannot read AWS leaves the
// step UNKNOWN: AWS_RESULT_UNKNOWN, with that step.
func TestExecuteUnknownStepBlocksAWSResultUnknown(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	e.lam.LoseResponse("UpdateFunctionCode", 1)
	// Every read after the lost answer fails: verify cannot say whether it applied.
	for range 12 {
		e.lam.RejectNext("GetFunction", &lambdatypes.ServiceException{Message: ptr("boom")})
	}
	res, err := s.Execute()
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockAWSResultUnknown {
		t.Fatalf("err = %v", err)
	}
	rows := e.steps(t, res.OpID)
	if len(rows) != 1 || rows[0].Status != model.StepUnknown || res.BlockStep != 1 {
		t.Fatalf("ledger = %+v, block step %d", rows, res.BlockStep)
	}
}

// finalObserve wraps the observation so that, once something was published (the
// observation after the steps), edit can change what the baseline would carry.
func (e *env) finalObserve(edit func(*model.Snapshot)) func(Deps) Deps {
	return func(d Deps) Deps {
		published := e.lam.CallCount("PublishVersion") // the fixture's own, before the run
		base := d.Observe
		d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
			snap, err := base(ctx, aliasName, targets)
			if err == nil && e.lam.CallCount("PublishVersion") > published {
				edit(&snap)
			}
			return snap, err
		}
		return d
	}
}

// The baseline is written from an observation taken AFTER all the steps, and a
// function whose observation lacks the RevisionId of the published configuration
// is NOT closed: that baseline would be "not comparable" for the next deploy,
// which reads as no drift. The close refuses explicitly, writes no baseline and
// leaves the generation where it was.
func TestExecuteRefusesToCloseWithABaselineThatIsNotComparable(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := e.finalObserve(func(s *model.Snapshot) {
		fs := s.Functions["a"]
		fs.Published.RevisionID = ""
		s.Functions["a"] = fs
	})(e.execDeps())
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	var be *BlockedError
	var inc *IncompleteBaselineError
	if !errors.As(err, &be) || be.Reason != model.BlockCheckFailed || !errors.As(err, &inc) || !errors.Is(err, ErrIncompleteSnapshot) {
		t.Fatalf("err = %v", err)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	if st.Generation != 1 || st.Availability != model.AvailabilityBlocked {
		t.Fatalf("state = %+v", st)
	}
	if _, err := e.bl.Get(t.Context(), rService, rStage, 2, ""); err == nil {
		t.Fatal("a baseline of generation 2 was written")
	}
	_ = res
}

// The new baseline comes from the observation taken after the steps: it carries
// the version this run published, not the one the plan was made against.
func TestExecuteBaselineIsObservedAfterTheSteps(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	doc, err := e.bl.Get(t.Context(), rService, rStage, 2, st.BaselineSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if got := servedVersion(doc.Snapshot.Functions["a"]); got != "2" || got == servedVersion(s.Baseline.Functions["a"]) {
		t.Fatalf("the baseline serves %q (the plan's baseline served %q)", got, servedVersion(s.Baseline.Functions["a"]))
	}
	_ = res
}

// The alias is where this run left it, or the close refuses.
func TestExecuteRefusesToCloseWhenTheAliasWasMovedBySomeoneElse(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := e.finalObserve(func(s *model.Snapshot) {
		fs := s.Functions["a"]
		fs.AliasRouting = map[string]float64{"1": 1}
		s.Functions["a"] = fs
	})(e.execDeps())
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	_, err = s.Execute()
	if !errors.Is(err, ErrAliasMismatch) {
		t.Fatalf("err = %v", err)
	}
}

// Per-function healthcheck and strategy: a function that wants provisioned
// concurrency flips directly (X6: it cannot be split), the others keep the
// service's strategy, and each uses its own health configuration.
func TestPlanUsesPerFunctionHealthAndDirectForProvisioned(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg}, pkgFn{key: "b", code: "code-b2"})
	in := e.execInput(h, "x1")
	in.FunctionHealth = map[string]alias.Health{"b": {Enabled: true, Payload: []byte(`{"ping":1}`), RequireHTTPStatus: true}}
	s := mustRun(t, e, in)
	for _, ps := range s.Plan.Steps {
		if ps.Spec.Alias == nil {
			continue
		}
		switch ps.Function {
		case "a":
			if ps.Spec.Alias.Strategy != deployer.RolloutStrategyDirect {
				t.Fatalf("a (provisioned) has strategy %q", ps.Spec.Alias.Strategy)
			}
		case "b":
			if ps.Spec.Alias.Strategy == deployer.RolloutStrategyDirect || !ps.Spec.Alias.Health.RequireHTTPStatus || string(ps.Spec.Alias.Health.Payload) != `{"ping":1}` {
				t.Fatalf("b params = %+v", ps.Spec.Alias)
			}
		}
	}
}

// The HTTP API is reconciled after every function step and before the validation
// (L2's order, which Execute follows step by step).
func TestPlanReconcilesTheHTTPAPIAfterTheFunctionSteps(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b"})
	in := e.execInput(h, "x1")
	in.HTTPAPI = &httpapisteps.ReconcileInput{Desired: apiv2.Desired{Name: "api"}, Revision: "abc"}
	s := mustRun(t, e, in)
	k := kinds(s.Plan)
	api := slices.Index(k, model.StepReconcileHTTPAPI)
	val := slices.Index(k, model.StepValidateService)
	lastFn := -1
	for i, kind := range k {
		if kind == model.StepUpdateAlias || kind == model.StepValidateStage {
			lastFn = i
		}
	}
	if api < 0 || api < lastFn || api > val {
		t.Fatalf("order = %v (api %d, last function step %d, validate %d)", k, api, lastFn, val)
	}
}

// The OP is RUNNING from the first step and its phase follows the step kinds: it is
// what `status` shows while the deploy is in flight.
func TestExecuteOpPhasesFollowTheSteps(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	opID := s.Op.SK[len("OP#"):]
	seen := map[model.Phase]bool{}
	peek := func(want model.Phase) {
		op, err := e.store.GetOp(t.Context(), rPK, opID)
		if err != nil || op.Status != model.OpRunning || op.Phase != want {
			t.Errorf("during %s the OP is %+v (%v)", want, op, err)
		}
		seen[want] = true
	}
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { // PREFLIGHT
		peek(model.PhaseRollingOut)
		return fakes.InvokeResult{}, nil
	})
	var last model.Phase
	e.lam.SetInvokeHandler(e.names["a"], "live", func(string, []byte) (fakes.InvokeResult, error) { // stages and VALIDATE_SERVICE
		op, _ := e.store.GetOp(t.Context(), rPK, opID)
		last = op.Phase
		return fakes.InvokeResult{}, nil
	})
	if _, err := s.Execute(); err != nil {
		t.Fatal(err)
	}
	if !seen[model.PhaseRollingOut] || last != model.PhaseValidatingService {
		t.Fatalf("phases seen %v, last healthcheck in %s", seen, last)
	}
}

// After the close the lease is released and nothing renews it again: a renewal
// that landed after the release would be refused by the fence, mark the lease lost
// and cancel the work context of a deploy that already succeeded.
func TestExecuteStopsTheRenewalBeforeTheClose(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, _, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // the renewer spins on the virtual clock: a surviving one would have tried by now
	if cause := context.Cause(s.Ctx); cause != nil {
		t.Fatalf("the work context was canceled after the close: %v", cause)
	}
	if err := s.Lease.GuardWrite(); err != nil {
		t.Fatalf("lease marked lost after a clean close: %v", err)
	}
}

// The OP is RUNNING before the first step, whatever that step is (ENSURE_IAM and
// a plan whose first steps have no phase of their own included): the block and the
// status of an interrupted deploy depend on it.
func TestExecuteMovesTheOpToRunningBeforeAnyStep(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	if s.Op.Status != model.OpPending {
		t.Fatalf("op = %+v", s.Op)
	}
	if err := newExecutor(s).start(); err != nil {
		t.Fatal(err)
	}
	op, _ := e.store.GetOp(t.Context(), rPK, s.Op.SK[len("OP#"):])
	if op.Status != model.OpRunning || op.Revision != s.Op.Revision+1 {
		t.Fatalf("op after start = %+v", op)
	}
	if n := len(e.steps(t, s.Op.SK[len("OP#"):])); n != 0 {
		t.Fatalf("%d steps ran before the first", n)
	}
}

// The text of the refusal names the way out (classic path, or a validable change).
func TestUnsupportedPlanMessageNamesTheWorkaround(t *testing.T) {
	msg := (&UnsupportedPlanError{Reason: "x. " + Workaround}).Error()
	for _, want := range []string{"--state-table", "--package-bucket", "classic path", "validated"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q: %s", want, msg)
		}
	}
}
