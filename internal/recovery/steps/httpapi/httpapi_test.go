package httpapi_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func desiredOf(t *testing.T, row model.Step) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(row.Desired), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestReconcileNotesThePreviousDeploymentAndPromotes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	res, err := e.steps(e.engine()).Reconcile(t.Context(), newInput(false))
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if got := e.gw.activeDeployment(); got != "d-1" {
		t.Fatalf("stage serves %s", got)
	}
	rows := e.ledger()
	if len(rows) != 1 || rows[0].Kind != model.StepReconcileHTTPAPI {
		t.Fatalf("ledger = %+v", rows)
	}
	d := desiredOf(t, rows[0])
	if d["previousDeployment"] != "d-0" || d["revision"] != "rev-abc" || d["action"] != "reconcile" {
		t.Fatalf("desired = %v", d)
	}
	var r map[string]any
	_ = json.Unmarshal([]byte(rows[0].Result), &r)
	if r["newDeployment"] != "d-1" || r["previousDeployment"] != "d-0" || r["stagePromoted"] != true {
		t.Fatalf("result = %v", r)
	}
	if e.perms.count() != 1 || e.gw.autoDeploy {
		t.Fatalf("permissions = %d, autoDeploy = %v", e.perms.count(), e.gw.autoDeploy)
	}
}

// Rule 5: Reconcile reads between its writes, so the guard is right before each one.
func TestGuardRunsRightBeforeEveryMutation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), newInput(true)); err != nil {
		t.Fatal(err)
	}
	mutations := map[string]bool{
		"UpdateStageAutoDeploy": true, "AddAPIGatewayPermission": true, "ReimportAPI": true,
		"CreateDeployment": true, "PromoteStage": true, "CreateAPIMapping": true,
	}
	seen := map[string]bool{}
	ev := e.log.get()
	for i, name := range ev {
		if !mutations[name] {
			continue
		}
		seen[name] = true
		if i == 0 || ev[i-1] != "guard" {
			t.Fatalf("%s at %d is not right after a guard: %v", name, i, ev)
		}
	}
	if len(seen) != len(mutations) {
		t.Fatalf("mutations seen = %v, want all of %v", seen, mutations)
	}
}

func TestAGuardRefusalStopsEveryMutation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	boom := errors.New("lease too short")
	s, err := httpapi.New(httpapi.Config{Engine: e.engine(), API: e.gw, Permissions: e.perms, Ledger: e.store, PK: pk, OpID: opID, Guard: func() error { return boom }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reconcile(t.Context(), newInput(true)); err == nil {
		t.Fatal("no error")
	}
	for _, m := range []string{"UpdateStageAutoDeploy", "ReimportAPI", "CreateDeployment", "PromoteStage", "CreateAPIMapping"} {
		if e.gw.count(m) != 0 {
			t.Fatalf("%s was called after the guard refused", m)
		}
	}
	if e.perms.count() != 0 || e.gw.activeDeployment() != "d-0" {
		t.Fatal("something changed")
	}
}

// The first step's "before" wins: a re-run after a half done reconcile must not
// take the half-promoted deployment as the previous one.
func TestThePreviousDeploymentSurvivesAFailedAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// The stage is promoted (d-1) and then the mapping fails: the step is FAILED.
	e.gw.failOn = map[string]error{"CreateAPIMapping": &smithy.GenericAPIError{Code: "BadRequestException"}}
	in := newInput(true)
	_, err := e.steps(e.engine()).Reconcile(t.Context(), in)
	if err == nil {
		t.Fatal("the mapping failure was not reported")
	}
	if e.gw.activeDeployment() != "d-1" {
		t.Fatalf("stage serves %s, want the half done d-1", e.gw.activeDeployment())
	}
	// Close the pending step as the resume does: verify says not applied (no mapping).
	if rows := e.ledger(); rows[0].Status != model.StepFailed {
		if _, rerr := e.engine().Resolve(t.Context(), engine.ResolveSpec{Verify: e.steps(e.engine()).VerifyReconcile(in.Desired, "d-0")}); !errors.Is(rerr, engine.ErrNotApplied) {
			t.Fatalf("resolve = %v", rerr)
		}
	}
	in.Retry = true
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	rows := e.ledger()
	if got := desiredOf(t, rows[len(rows)-1])["previousDeployment"]; got != "d-0" {
		t.Fatalf("the retry recorded %v as previous, want d-0", got)
	}
	// And the rollback goes to d-0, not to the half done d-1.
	if _, err := e.steps(e.engine()).RestoreStage(t.Context(), httpapi.RestoreInput{Desired: in.Desired, DeploymentOp: opID}); err != nil {
		t.Fatal(err)
	}
	if got := e.gw.activeDeployment(); got != "d-0" {
		t.Fatalf("after the rollback the stage serves %s", got)
	}
}

func TestRestoreStageGoesBackWithOneCallAndIsIdempotent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := newInput(false)
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	promotes := e.gw.count("PromoteStage")
	ri := httpapi.RestoreInput{Desired: in.Desired, DeploymentOp: opID}
	if _, err := e.steps(e.engine()).RestoreStage(t.Context(), ri); err != nil {
		t.Fatal(err)
	}
	if e.gw.activeDeployment() != "d-0" || e.gw.count("PromoteStage") != promotes+1 {
		t.Fatalf("stage = %s, promotes = %d", e.gw.activeDeployment(), e.gw.count("PromoteStage"))
	}
	// Already serving it: no call.
	if _, err := e.steps(e.engine()).RestoreStage(t.Context(), ri); err != nil {
		t.Fatal(err)
	}
	if e.gw.count("PromoteStage") != promotes+1 {
		t.Fatal("the stage was promoted again")
	}
	if rows := e.ledger(); len(rows) != 3 || desiredOf(t, rows[1])["action"] != "restore" {
		t.Fatalf("ledger = %+v", rows)
	}
}

// A rollback step may follow a FAILED step; the forward step may not.
func TestRestoreStageMayFollowAFailedStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := newInput(false)
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	e.gw.failOn = map[string]error{"ReimportAPI": &smithy.GenericAPIError{Code: "ValidationException"}}
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); err == nil {
		t.Fatal("no error")
	}
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("a forward step after FAILED: %v", err)
	}
	if _, err := e.steps(e.engine()).RestoreStage(t.Context(), httpapi.RestoreInput{Desired: in.Desired, DeploymentOp: opID}); err != nil {
		t.Fatalf("the rollback step: %v", err)
	}
}

func TestRestoreStageNeedsARecordedPreviousDeployment(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, err := e.steps(e.engine()).RestoreStage(t.Context(), httpapi.RestoreInput{Desired: desired(false), DeploymentOp: "op-never"})
	if !errors.Is(err, httpapi.ErrNoPreviousDeployment) || telemetry.ClassifyError(err) != telemetry.ClassValidation {
		t.Fatalf("err = %v", err)
	}
	// A new API had no deployment before: nothing to go back to.
	e.gw.active = ""
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), newInput(false)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.steps(e.engine()).RestoreStage(t.Context(), httpapi.RestoreInput{Desired: desired(false), DeploymentOp: opID}); !errors.Is(err, httpapi.ErrNoPreviousDeployment) {
		t.Fatalf("err = %v", err)
	}
	if len(e.ledger()) != 1 {
		t.Fatal("a refused restore wrote a step")
	}
}

func TestVerifyReconcileReadsTheStage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps(e.engine())
	d := desired(true)
	verify := s.VerifyReconcile(d, "d-0")
	if ok, _, err := verify(t.Context()); ok || err != nil {
		t.Fatalf("stage on the previous deployment: %v, %v", ok, err)
	}
	e.gw.active = "d-5" // promoted, but the domain mapping is not there yet
	if ok, _, err := verify(t.Context()); ok || err != nil {
		t.Fatalf("promoted without the mapping: %v, %v", ok, err)
	}
	e.gw.mappings = append(e.gw.mappings, apiv2Mapping(d))
	if ok, res, err := verify(t.Context()); !ok || err != nil || !strings.Contains(res, "d-5") {
		t.Fatalf("applied: %v, %q, %v", ok, res, err)
	}
	e.gw.failOn = map[string]error{"GetStage": &smithy.GenericAPIError{Code: "InternalServerError"}}
	if _, _, err := verify(t.Context()); err == nil {
		t.Fatal("a failed read must be an error")
	}
}

func TestAnAPIThatDoesNotExistYetIsNotApplied(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.apis = nil
	d := desired(false)
	d.APIID = ""
	if ok, _, err := e.steps(e.engine()).VerifyReconcile(d, "")(t.Context()); ok || err != nil {
		t.Fatalf("applied = %v, err = %v", ok, err)
	}
}

func TestALostResponseOnPromoteIsVerifiedAndARetryFinishes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.failOn = map[string]error{"PromoteStage": &smithy.GenericAPIError{Code: "InternalServerError"}}
	in := newInput(false)
	_, err := e.steps(e.engine()).Reconcile(t.Context(), in)
	if !errors.Is(err, engine.ErrNotApplied) {
		t.Fatalf("err = %v", err)
	}
	in.Retry = true
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if got := e.gw.activeDeployment(); got == "d-0" {
		t.Fatal("the retry did not promote")
	}
}

func TestAStageServerlessCreatedWithAutoDeployIsAdoptedPinningItsDeployment(t *testing.T) {
	t.Parallel()
	e := newEnv(t) // the stage serves d-0 with AutoDeploy on
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), newInput(false)); err != nil {
		t.Fatal(err)
	}
	if e.gw.autoDeploy {
		t.Fatal("AutoDeploy is still on")
	}
}

func TestARefusedCallKeepsTheAWSMessageInTheError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.failOn = map[string]error{"UpdateStageAutoDeploy": &smithy.GenericAPIError{Code: "BadRequestException", Message: "Invalid\nrequest: deploymentId is required"}}
	_, err := e.steps(e.engine()).Reconcile(t.Context(), newInput(false))
	if err == nil || !strings.Contains(err.Error(), "Reconcile: BadRequestException: Invalid request: deploymentId is required") {
		t.Fatalf("err = %v", err)
	}
}

func TestInvalidInputWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := newInput(false)
	in.Revision = ""
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); !errors.Is(err, httpapi.ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	if _, err := httpapi.New(httpapi.Config{}); !errors.Is(err, httpapi.ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	if len(e.ledger()) != 0 {
		t.Fatal("a step was written")
	}
}

func TestNewClientBuilds(t *testing.T) {
	t.Parallel()
	if httpapi.NewClient(aws.Config{Region: "us-east-1", RetryMaxAttempts: 5}, account) == nil {
		t.Fatal("no client")
	}
}

func TestStepSpanTelemetry(t *testing.T) {
	t.Parallel()
	t.Run("success", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		rec, ctx := telemetrytest.NewRecorder(t)
		if _, err := e.steps(e.engine()).Reconcile(ctx, newInput(true)); err != nil {
			t.Fatal(err)
		}
		step := rec.One(t, telemetry.SpanStep)
		step.RequireAttr(t, "step.kind", "RECONCILE_HTTP_API")
		step.RequireAttr(t, "step.status", "CONFIRMED")
		step.RequireAttr(t, "step.seq", 1)
		step.RequireNoAttr(t, "error.class")
		if len(rec.Children(step)) != 2 {
			t.Fatalf("children = %d", len(rec.Children(step)))
		}
		telemetrytest.AssertNoValue(t, rec, secret)
	})
	t.Run("error path", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		rec, ctx := telemetrytest.NewRecorder(t)
		e.gw.failOn = map[string]error{"ReimportAPI": &smithy.GenericAPIError{Code: "ValidationException", Message: "bad " + secret}}
		_, err := e.steps(e.engine()).Reconcile(ctx, newInput(true))
		var failed *engine.StepFailedError
		if !errors.As(err, &failed) {
			t.Fatalf("err = %v", err)
		}
		step := rec.One(t, telemetry.SpanStep)
		step.RequireError(t, telemetry.ClassValidation)
		step.RequireAttr(t, "step.status", "FAILED")
		telemetrytest.AssertNoValue(t, rec, secret)
		for _, row := range e.ledger() {
			if strings.Contains(row.Desired, secret) || strings.Contains(row.Result, secret) {
				t.Fatalf("the ledger has the domain: %+v", row)
			}
		}
	})
	t.Run("restore", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		in := newInput(false)
		if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		rec, ctx := telemetrytest.NewRecorder(t)
		if _, err := e.steps(e.engine()).RestoreStage(ctx, httpapi.RestoreInput{Desired: in.Desired, DeploymentOp: opID}); err != nil {
			t.Fatal(err)
		}
		step := rec.One(t, telemetry.SpanStep)
		step.RequireAttr(t, "step.kind", "RECONCILE_HTTP_API")
		step.RequireAttr(t, "step.seq", 2)
	})
}

// A new owned API: CreateAPI and EnsureAPIStage are mutations too, each right
// after a guard.
func TestGuardRunsBeforeCreatingAnOwnedAPIAndItsStage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.apis, e.gw.active = nil, ""
	in := newInput(false)
	in.Desired.APIID = ""
	res, err := e.steps(e.engine()).Reconcile(t.Context(), in)
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if e.gw.count("CreateAPI") != 1 || e.gw.count("EnsureAPIStage") != 1 {
		t.Fatalf("CreateAPI %d EnsureAPIStage %d", e.gw.count("CreateAPI"), e.gw.count("EnsureAPIStage"))
	}
	ev := e.log.get()
	for i, name := range ev {
		if (name == "CreateAPI" || name == "EnsureAPIStage") && ev[i-1] != "guard" {
			t.Fatalf("%s is not right after a guard: %v", name, ev)
		}
	}
	if d := desiredOf(t, e.ledger()[0]); d["previousDeployment"] != "" {
		t.Fatalf("a new API has no previous deployment: %v", d)
	}
}

// The rollback reads the "before" from the ledger of the deploy it undoes, not
// from its own operation.
func TestRestoreStageReadsTheDeployOperationNotItsOwn(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := newInput(false)
	if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	// The rollback runs as another operation (its own ledger is empty).
	s, err := httpapi.New(httpapi.Config{Engine: e.engine(), API: e.gw, Permissions: e.perms, Ledger: e.store, PK: pk, OpID: "op-rollback", Guard: e.lease.Guard})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestoreStage(t.Context(), httpapi.RestoreInput{Desired: in.Desired, DeploymentOp: opID}); err != nil {
		t.Fatal(err)
	}
	if got := e.gw.activeDeployment(); got != "d-0" {
		t.Fatalf("stage serves %s", got)
	}
	if _, err := s.RestoreStage(t.Context(), httpapi.RestoreInput{Desired: in.Desired, DeploymentOp: "op-rollback"}); !errors.Is(err, httpapi.ErrNoPreviousDeployment) {
		t.Fatalf("an operation with no reconcile: %v", err)
	}
}
