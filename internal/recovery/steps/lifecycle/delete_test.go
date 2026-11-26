package lifecycle_test

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

func forward(name string) lifecycle.DeleteInput {
	return lifecycle.DeleteInput{Name: name, Alias: "live", Mode: lifecycle.DeleteAfterValidation}
}

// SPEC #tareas X5: a delete never happens before the whole service is validated.
// It is the only step that cannot be undone, so every way of "not validated yet"
// must leave AWS untouched and write no step.
func TestDeleteNeverRunsBeforeValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]func(e *env){
		"empty ledger":            func(*env) {},
		"only the forward steps":  func(e *env) { e.run(model.StepEnsureIAM); e.run(model.StepUpdateAlias) },
		"validate stage only":     func(e *env) { e.run(model.StepValidateStage) },
		"a step after validation": func(e *env) { e.run(model.StepValidateService); e.run(model.StepSyncTriggers) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.seed(fnName)
			setup(e)
			before := len(e.ledger())
			_, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
			if !errors.Is(err, lifecycle.ErrValidationPending) {
				t.Fatalf("err = %v, want ErrValidationPending", err)
			}
			if got := e.lam.deleteCalls(); got != 0 {
				t.Fatalf("DeleteFunction was called %d times before validation", got)
			}
			if got := e.lam.CallCount("DeleteFunction"); got != 0 {
				t.Fatalf("fake saw %d deletes", got)
			}
			if !e.exists(fnName) {
				t.Fatal("the function was deleted")
			}
			if got := len(e.ledger()); got != before {
				t.Fatalf("the ledger grew from %d to %d steps: a refused delete must write nothing", before, got)
			}
		})
	}
}

func TestDeleteRefusesWhenValidationIsNotConfirmed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	// A validation that failed is a FAILED step: the deploy is stopped, not validated.
	if _, err := e.eng.Run(t.Context(), engine.Spec{Kind: model.StepValidateService, Call: failing}); err == nil {
		t.Fatal("the validation step must fail")
	}
	_, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
	if !errors.Is(err, lifecycle.ErrValidationPending) && !errors.Is(err, lifecycle.ErrLedgerNotClean) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.deleteCalls() != 0 || !e.exists(fnName) {
		t.Fatal("a failed validation must not let a delete through")
	}
}

func TestDeleteAfterValidationDeletesAndConfirms(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.seed("svc-dev-other")
	e.run(model.StepValidateService)
	res, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != model.StepConfirmed || e.exists(fnName) {
		t.Fatalf("status = %s, exists = %v", res.Status, e.exists(fnName))
	}
	if !e.exists("svc-dev-other") {
		t.Fatal("another function was deleted")
	}
	last := e.ledger()[1]
	if last.Kind != model.StepDeleteFunction || last.Status != model.StepConfirmed {
		t.Fatalf("ledger step: %+v", last)
	}
	// The call carries no qualifier (a qualifier deletes one version only) and no
	// RevisionId (Lambda does not accept it on DeleteFunction).
	if got := e.lam.deletes; len(got) != 1 || got[0].Qualifier != nil {
		t.Fatalf("delete inputs: %+v", got)
	}
}

func TestSeveralDeletesRunAfterTheValidationInOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed("a")
	e.seed("b")
	e.run(model.StepValidateService)
	for _, n := range []string{"a", "b"} {
		if _, err := e.steps.DeleteFunction(t.Context(), forward(n)); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
	if e.exists("a") || e.exists("b") {
		t.Fatal("both functions must be gone")
	}
}

func TestDeleteRespectsAliasTriggerAndRoutingProtection(t *testing.T) {
	t.Parallel()
	cases := map[string]func(e *env){
		"another alias":     func(e *env) { e.lam.aliases = []string{"live", "canary"} },
		"a trigger":         func(e *env) { e.lam.mappings[fnName] = []string{"uuid-1"} },
		"a trigger on live": func(e *env) { e.lam.mappings[fnName+":live"] = []string{"uuid-2"} },
		"a rollout in course": func(e *env) {
			e.lam.routing = map[string]float64{"live": 0.1}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.seed(fnName)
			setup(e)
			e.run(model.StepValidateService)
			res, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
			if !errors.Is(err, lifecycle.ErrDeleteProtected) {
				t.Fatalf("err = %v, want ErrDeleteProtected", err)
			}
			if res.Status != model.StepFailed {
				t.Fatalf("status = %s: a refusal is a definite FAILED step", res.Status)
			}
			if e.lam.deleteCalls() != 0 || !e.exists(fnName) {
				t.Fatal("a protected function must not be deleted")
			}
			if got := telemetry.ClassifyError(err); got != telemetry.ClassValidation {
				t.Fatalf("error.class = %s", got)
			}
		})
	}
}

func TestDeleteFailsClosedWithoutTheListings(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	e.steps.Triggers = nil
	if _, err := e.steps.DeleteFunction(t.Context(), forward(fnName)); !errors.Is(err, lifecycle.ErrInvalidInput) {
		t.Fatalf("err = %v, want ErrInvalidInput", err)
	}
	e.steps.Triggers = e.lam
	e.steps.Aliases = nil
	if _, err := e.steps.DeleteFunction(t.Context(), forward(fnName)); !errors.Is(err, lifecycle.ErrInvalidInput) {
		t.Fatalf("err = %v, want ErrInvalidInput", err)
	}
	if e.lam.deleteCalls() != 0 || !e.exists(fnName) {
		t.Fatal("nothing may be deleted when the protection cannot be checked")
	}
}

func TestDeleteRejectsNamesThatCouldDeleteSomethingElse(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	for _, name := range []string{"", fnName + ":live", fnName + ":1", "arn:aws:lambda:us-east-1:123456789012:function:" + fnName, "a b", "$LATEST"} {
		if _, err := e.steps.DeleteFunction(t.Context(), forward(name)); !errors.Is(err, lifecycle.ErrInvalidInput) {
			t.Fatalf("name %q: err = %v", name, err)
		}
	}
	if e.lam.deleteCalls() != 0 {
		t.Fatal("no call for an invalid name")
	}
}

func TestDeleteOfAFunctionAlreadyGoneConfirmsWithoutCalling(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.run(model.StepValidateService)
	res, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != model.StepConfirmed || e.lam.deleteCalls() != 0 {
		t.Fatalf("status = %s, delete calls = %d", res.Status, e.lam.deleteCalls())
	}
}

// CH-10.1: the process dies during a delete; on resume the function no longer
// exists and the step is confirmed (here, the response is lost after Lambda applied it).
func TestDeleteLostResponseIsConfirmedByVerify(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	e.lam.LoseResponse("DeleteFunction", 1)
	res, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
	if err != nil {
		t.Fatalf("verify must close the step: %v", err)
	}
	if res.Status != model.StepConfirmed || !res.AlreadyApplied || e.exists(fnName) {
		t.Fatalf("res = %+v exists = %v", res, e.exists(fnName))
	}
	if e.lam.CallCount("DeleteFunction") != 1 {
		t.Fatal("the delete must not be repeated")
	}
}

func TestDeleteVerifyReadsAWS(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	applied, _, err := e.steps.VerifyDelete(fnName)(t.Context())
	if err != nil || applied {
		t.Fatalf("existing function: applied = %v err = %v", applied, err)
	}
	if _, err := e.lam.Lambda.DeleteFunction(t.Context(), deleteInput(fnName)); err != nil {
		t.Fatal(err)
	}
	applied, _, err = e.steps.VerifyDelete(fnName)(t.Context())
	if err != nil || !applied {
		t.Fatalf("gone function: applied = %v err = %v", applied, err)
	}
}

// Rollback of a deploy that created functions: only a function this operation
// created may be deleted, and no validation is required (the deploy failed).
func TestRollbackDeletesOnlyFunctionsTheOperationCreated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps.CreateFunction(t.Context(), createInput()); err != nil {
		t.Fatal(err)
	}
	e.seed("svc-dev-old") // exists since before the deploy

	rb := func(name string) lifecycle.DeleteInput {
		return lifecycle.DeleteInput{Name: name, Alias: "live", Mode: lifecycle.DeleteCreated, CreatedInOp: opID}
	}
	if _, err := e.steps.DeleteFunction(t.Context(), rb("svc-dev-old")); !errors.Is(err, lifecycle.ErrNotCreatedByOperation) {
		t.Fatalf("err = %v, want ErrNotCreatedByOperation", err)
	}
	if !e.exists("svc-dev-old") || e.lam.deleteCalls() != 0 {
		t.Fatal("a function that predates the deploy must survive the rollback")
	}
	if _, err := e.steps.DeleteFunction(t.Context(), rb(fnName)); err != nil {
		t.Fatal(err)
	}
	if e.exists(fnName) {
		t.Fatal("the created function must be deleted")
	}
	// Mode and creator are consistent.
	if _, err := e.steps.DeleteFunction(t.Context(), lifecycle.DeleteInput{Name: fnName, Alias: "live", Mode: lifecycle.DeleteCreated}); !errors.Is(err, lifecycle.ErrInvalidInput) {
		t.Fatalf("rollback delete without the operation that created it: %v", err)
	}
}

// AfterFailed is only for rollback steps: a forward delete after a FAILED step is
// refused, a rollback delete goes on.
func TestAfterFailedOnlyForTheRollbackDelete(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps.CreateFunction(t.Context(), createInput()); err != nil {
		t.Fatal(err)
	}
	e.run(model.StepValidateService)
	if _, err := e.eng.Run(t.Context(), engine.Spec{Kind: model.StepSyncTriggers, Call: failing}); err == nil {
		t.Fatal("step must fail")
	}
	if _, err := e.steps.DeleteFunction(t.Context(), forward(fnName)); err == nil {
		t.Fatal("a forward delete after a FAILED step must be refused")
	}
	if !e.exists(fnName) {
		t.Fatal("forward delete ran after a failure")
	}
	res, err := e.steps.DeleteFunction(t.Context(), lifecycle.DeleteInput{Name: fnName, Alias: "live", Mode: lifecycle.DeleteCreated, CreatedInOp: opID})
	if err != nil || res.Status != model.StepConfirmed || e.exists(fnName) {
		t.Fatalf("rollback delete: %+v %v", res, err)
	}
}

func TestDeleteTelemetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := e.steps.DeleteFunction(ctx, forward(fnName)); err != nil {
		t.Fatal(err)
	}
	var step telemetrytest.Span
	for _, s := range rec.Named(telemetry.SpanStep) {
		if s.String("step.kind") == "DELETE_FUNCTION" {
			step = s
		}
	}
	step.RequireAttr(t, "step.function", fnName)
	step.RequireAttr(t, "step.status", "CONFIRMED")
	step.RequireNoAttr(t, "error.class")
	telemetrytest.AssertNoValue(t, rec, secret)
}

func TestDeleteRefusalTelemetryCarriesTheErrorClass(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.lam.mappings[fnName] = []string{"uuid-" + secret}
	e.run(model.StepValidateService)
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := e.steps.DeleteFunction(ctx, forward(fnName)); !errors.Is(err, lifecycle.ErrDeleteProtected) {
		t.Fatalf("err = %v", err)
	}
	var step telemetrytest.Span
	for _, s := range rec.Named(telemetry.SpanStep) {
		if s.String("step.kind") == "DELETE_FUNCTION" {
			step = s
		}
	}
	step.RequireError(t, telemetry.ClassValidation)
	step.RequireAttr(t, "step.status", "FAILED")
	// The mapping ids are not secrets by themselves, but the step must not copy
	// what it reads from AWS into spans or into the error that reaches them.
	telemetrytest.AssertNoValue(t, rec, secret)
}

var _ = fakes.ErrResponseLost
