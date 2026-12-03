package lifecycle_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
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

// seedStep writes a step row of another operation, as a ledger left by a run
// that was cut or failed.
func (e *env) seedStep(op string, kind model.StepKind, status model.StepStatus, desired string) {
	e.t.Helper()
	row := model.Step{Key: model.Key{PK: pk, SK: model.StepSK(op, 1)}, Kind: kind, Status: status, Desired: desired}
	if err := e.store.Do(e.t.Context(), store.Create(row)); err != nil {
		e.t.Fatal(err)
	}
}

// The rollback deletes only what the operation CONFIRMED creating: a FAILED
// create is somebody else's function, and INTENT/UNKNOWN are not settled.
func TestRollbackRefusesDeleteWhenCreateWasNotConfirmed(t *testing.T) {
	t.Parallel()
	for _, status := range []model.StepStatus{model.StepFailed, model.StepIntent, model.StepUnknown} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.seed(fnName)
			e.seedStep("op-0", model.StepCreateFunction, status, `{"function":"`+fnName+`"}`)
			_, err := e.steps.DeleteFunction(t.Context(), lifecycle.DeleteInput{Name: fnName, Mode: lifecycle.DeleteCreated, CreatedInOp: "op-0"})
			if !errors.Is(err, lifecycle.ErrNotCreatedByOperation) {
				t.Fatalf("err = %v, want ErrNotCreatedByOperation", err)
			}
			if e.lam.deleteCalls() != 0 || !e.exists(fnName) {
				t.Fatal("a function whose create is not CONFIRMED must not be deleted")
			}
		})
	}
}

// Rule 5: the reads come first, then the guard, then DeleteFunction, with
// nothing in between.
func TestDeleteGuardRunsRightBeforeDeleteFunction(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	inner := e.steps.Guard
	e.steps.Guard = func() error {
		e.lam.mu.Lock()
		e.lam.log("guard")
		e.lam.mu.Unlock()
		return inner()
	}
	if _, err := e.steps.DeleteFunction(t.Context(), forward(fnName)); err != nil {
		t.Fatal(err)
	}
	got := e.lam.eventList()
	// get (existing function), aliases, mappings for the name and for name:live, guard, delete.
	want := []string{"get", "aliases", "mappings", "mappings", "guard", "delete"}
	// the fixture ran no other AWS call before: drop the seeding read, if any.
	if len(got) < len(want) || !reflect.DeepEqual(got[len(got)-len(want):], want) {
		t.Fatalf("events = %v, want a tail of %v", got, want)
	}
}

func TestDeleteWithRefusingGuardNeverCallsDeleteFunction(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	e.steps.Guard = func() error { return errors.New("lease has less than 30s left") }
	res, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
	if err == nil || res.Status == model.StepConfirmed {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if e.lam.deleteCalls() != 0 || !e.exists(fnName) {
		t.Fatal("the guard refused: nothing may be deleted")
	}
}

func TestDeleteRequiresAGuard(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	e.steps.Guard = nil
	if _, err := e.steps.DeleteFunction(t.Context(), forward(fnName)); !errors.Is(err, lifecycle.ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.deleteCalls() != 0 {
		t.Fatal("no delete without a guard")
	}
}

// The offender is on the second page: a function with a trigger there must not
// be deleted, and a failing page fails closed.
func TestDeleteReadsEveryPageOfAliasesAndMappings(t *testing.T) {
	t.Parallel()
	cases := map[string]func(e *env){
		"alias on page 2": func(e *env) {
			e.lam.aliases = []string{"live", "canary"}
			e.lam.pageSize = 1
		},
		"mapping on page 2": func(e *env) {
			e.lam.mappings[fnName] = []string{"uuid-1"}
			e.lam.pageSize, e.lam.emptyFirst = 1, true
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.seed(fnName)
			setup(e)
			e.run(model.StepValidateService)
			if _, err := e.steps.DeleteFunction(t.Context(), forward(fnName)); !errors.Is(err, lifecycle.ErrDeleteProtected) {
				t.Fatalf("err = %v, want ErrDeleteProtected", err)
			}
			if e.lam.deleteCalls() != 0 || !e.exists(fnName) {
				t.Fatal("the offender on page 2 was missed")
			}
		})
	}
	for name, setup := range map[string]func(e *env){
		"aliases page 2 fails": func(e *env) { e.lam.aliases = []string{"live", "live"} },
		"mappings page 2 fails": func(e *env) {
			e.lam.mappings[fnName] = []string{"u1", "u2"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.seed(fnName)
			setup(e)
			e.lam.pageSize, e.lam.pageErr = 1, errors.New("boom page 2")
			if name == "mappings page 2 fails" {
				e.lam.emptyFirst = true
			}
			e.run(model.StepValidateService)
			res, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
			if err == nil || res.Status == model.StepConfirmed {
				t.Fatalf("res = %+v err = %v", res, err)
			}
			if e.lam.deleteCalls() != 0 || !e.exists(fnName) {
				t.Fatal("a failed page must fail closed")
			}
		})
	}
}

// A confirmed validation that was skipped (health disabled) or that carries no
// result is not a validation.
func TestDeleteRefusesAValidationThatWasSkipped(t *testing.T) {
	t.Parallel()
	for name, result := range map[string]string{
		"skipped":      `{"healthcheck":"skipped"}`,
		"no result":    ``,
		"other field":  `{"decision":"promote"}`,
		"not json":     `passed`,
		"empty object": `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.seed(fnName)
			e.runResult(model.StepValidateService, result)
			before := len(e.ledger())
			if _, err := e.steps.DeleteFunction(t.Context(), forward(fnName)); !errors.Is(err, lifecycle.ErrValidationPending) {
				t.Fatalf("err = %v, want ErrValidationPending", err)
			}
			if e.lam.deleteCalls() != 0 || !e.exists(fnName) || len(e.ledger()) != before {
				t.Fatal("a skipped validation must leave AWS and the ledger untouched")
			}
		})
	}
}

// DeleteFunction answering not found after the read found the function means the
// wanted state already holds: the step is CONFIRMED, not FAILED.
func TestDeleteNotFoundFromDeleteFunctionIsAlreadyAbsent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	e.lam.RejectNext("DeleteFunction", &lambdatypes.ResourceNotFoundException{Message: aws.String("gone")})
	res, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if !strings.Contains(res.Result, "already_absent") {
		t.Fatalf("result = %s", res.Result)
	}
}

type specRunner struct{ specs []engine.Spec }

func (r *specRunner) Run(_ context.Context, s engine.Spec) (engine.Result, error) {
	r.specs = append(r.specs, s)
	return engine.Result{}, nil
}

// AfterFailed is set for the rollback delete and only for it, whatever the gate does.
func TestAfterFailedIsSetOnlyOnTheRollbackDelete(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	e.seedStep("op-0", model.StepCreateFunction, model.StepConfirmed, `{"function":"`+fnName+`"}`)
	r := &specRunner{}
	e.steps.Engine = r
	if _, err := e.steps.DeleteFunction(t.Context(), forward(fnName)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.steps.DeleteFunction(t.Context(), lifecycle.DeleteInput{Name: fnName, Mode: lifecycle.DeleteCreated, CreatedInOp: "op-0"}); err != nil {
		t.Fatal(err)
	}
	if len(r.specs) != 2 || r.specs[0].AfterFailed || !r.specs[1].AfterFailed {
		t.Fatalf("AfterFailed forward/rollback = %v", r.specs)
	}
}

// DEV-898: the strong guard (a read of STATE) runs right before DeleteFunction and, when it refuses, nothing is deleted
// even though the plain guard would pass.
func TestDeleteWithRefusingStrongGuardNeverCallsDeleteFunction(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	e.steps.StrongGuard = func(context.Context) error { return errors.New("lease lost to another owner") }
	res, err := e.steps.DeleteFunction(t.Context(), forward(fnName))
	if err == nil || res.Status == model.StepConfirmed {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if e.lam.deleteCalls() != 0 || !e.exists(fnName) {
		t.Fatal("the strong guard refused: nothing may be deleted")
	}
}

func TestDeleteWithPassingStrongGuardDeletes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName)
	e.run(model.StepValidateService)
	calls := 0
	e.steps.StrongGuard = func(context.Context) error { calls++; return nil }
	if _, err := e.steps.DeleteFunction(t.Context(), forward(fnName)); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || e.exists(fnName) {
		t.Fatalf("strong guard calls = %d, exists = %v", calls, e.exists(fnName))
	}
}
