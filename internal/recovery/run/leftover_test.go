package run

// DEV-1017: a deploy that creates a function and fails before its alias moves must not leave the service blocked.

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// newFunctionService is a service with `a` (generation 1) and a package that adds `b`, a function that does
// not exist yet. b's first version fails its healthcheck.
func newFunctionService(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	e.names["b"] = rService + "-" + rStage + "-b"
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b"})
	e.failHealth("b", "1")
	return e, h
}

func (e *env) functionExists(t *testing.T, key string) bool {
	t.Helper()
	_, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(e.names[key])})
	return err == nil
}

func (e *env) healthyAgain(key, version string) {
	e.lam.SetInvokeHandler(e.names[key], version, func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
}

func (e *env) stepKinds(t *testing.T, opID string) map[model.StepKind]model.StepStatus {
	t.Helper()
	out := map[model.StepKind]model.StepStatus{}
	for _, r := range e.steps(t, opID) {
		out[r.Kind] = r.Status
	}
	return out
}

// The operation closes FAILED and deletes the function it created (its CREATE_FUNCTION is CONFIRMED in its own ledger),
// so the next observation finds nothing the baseline does not know, and the next deploy creates it again.
func TestFailedDeployDeletesTheFunctionItCreated(t *testing.T) {
	e, h := newFunctionService(t)
	before := e.cbvState(t)

	rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x1"), "req-1"))
	var he *alias.HealthcheckError
	if !errors.As(err, &he) {
		t.Fatalf("err = %v, want the failed healthcheck", err)
	}
	e.requireFailedFreeWithoutChange(t, before, rep, err)
	kinds := e.stepKinds(t, rep.OperationID)
	if kinds[model.StepCreateFunction] != model.StepConfirmed || kinds[model.StepDeleteFunction] != model.StepConfirmed {
		t.Fatalf("ledger kinds = %v, want CREATE_FUNCTION and DELETE_FUNCTION CONFIRMED", kinds)
	}
	if e.functionExists(t, "b") {
		t.Fatal("the function the failed deploy created is still in AWS")
	}
	if !e.functionExists(t, "a") {
		t.Fatal("the function that existed before was deleted")
	}

	e.healthyAgain("b", "1")
	rep, err = Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x2"), "req-2"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the deploy after the failure: %v, report %+v", err, rep)
	}
	if !e.functionExists(t, "b") || e.aliasVersion(t, "b") != "1" {
		t.Fatal("b was not created with its alias by the next deploy")
	}
}

// When the delete is refused the function stays: it is a leftover of a FAILED operation of this service, not drift. The
// service is not blocked and the next deploy takes the function over (it publishes a version and creates its alias).
func TestLeftoverOfAFailedOperationIsNotDrift(t *testing.T) {
	e, h := newFunctionService(t)
	before := e.cbvState(t)
	e.lam.RejectNext("DeleteFunction", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "no delete", Fault: smithy.FaultClient})

	rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x1"), "req-1"))
	var he *alias.HealthcheckError
	if !errors.As(err, &he) {
		t.Fatalf("err = %v, want the failed healthcheck", err)
	}
	e.requireFailedFreeWithoutChange(t, before, rep, err)
	if !e.functionExists(t, "b") {
		t.Fatal("the delete was refused, so the function must still exist for this test to prove anything")
	}
	if got := e.stepKinds(t, rep.OperationID)[model.StepDeleteFunction]; got != model.StepFailed {
		t.Fatalf("DELETE_FUNCTION is %q, want FAILED", got)
	}

	e.healthyAgain("b", "1") // the leftover already holds version 1 with the same code: the fix is on the other side
	e.healthyAgain("b", "2")
	rep, err = Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x2"), "req-2"))
	var be *BlockedError
	if errors.As(err, &be) {
		t.Fatalf("the leftover blocked the service: %v", be)
	}
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the deploy after the leftover: %v, report %+v", err, rep)
	}
	if v := e.aliasVersion(t, "b"); v == "" {
		t.Fatal("b has no alias after the deploy that took it over")
	}
}

// A function that exists, is not in the baseline and no FAILED or ROLLED_BACK operation created is still drift.
func TestUnexplainedFunctionIsStillDrift(t *testing.T) {
	e, h := newFunctionService(t)
	e.serverlessFn("b", "someone-created-this") // by hand, with no operation behind it
	_, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x1"), "req-1"))
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockDrift {
		t.Fatalf("err = %v, want BLOCKED by DRIFT", err)
	}
}
