package iam_test

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/iam"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func TestEnsureIAMCreatesTheRoleAsARecordedStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps(e.engine())
	res, err := s.EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy("*", "s3:GetObject")}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != model.StepConfirmed {
		t.Fatalf("status = %s", res.Status)
	}
	role, ok := e.iam.role(roleName)
	if !ok || role.ManagedBy != config.ManagedBy || len(role.Policies["p"]) == 0 {
		t.Fatalf("role = %+v", role)
	}
	rows := e.ledger()
	if len(rows) != 1 || rows[0].Kind != model.StepEnsureIAM || rows[0].Status != model.StepConfirmed {
		t.Fatalf("ledger = %+v", rows)
	}
	if rows[0].Result != canon(t, map[string]any{"created": true, "updated": false}) {
		t.Fatalf("result = %s", rows[0].Result)
	}
}

func TestEnsureIAMTwiceChangesNothingTheSecondTime(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps(e.engine())
	in := input(map[string]map[string]any{"p": policy("*", "s3:GetObject")})
	if _, err := s.EnsureIAM(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	puts, trusts, creates := e.iam.count("PutPolicy"), e.iam.count("UpdateTrust"), e.iam.count("CreateRole")
	if _, err := s.EnsureIAM(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if e.iam.count("PutPolicy") != puts || e.iam.count("UpdateTrust") != trusts || e.iam.count("CreateRole") != creates {
		t.Fatal("the second run wrote to IAM")
	}
	if rows := e.ledger(); len(rows) != 2 || rows[1].Result != canon(t, map[string]any{"created": false, "updated": false}) {
		t.Fatalf("ledger = %+v", rows)
	}
}

// Rule 5: EnsureRole reads first and writes later, so the guard runs right
// before EVERY mutating IAM call, not only once before the step.
func TestGuardRunsRightBeforeEveryMutation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// The role has no trust yet, so adding the service is an addition the rule lets through.
	e.iam.seed(roleName, nil, config.ManagedBy, map[string]map[string]any{"a": policy("*", "s3:GetObject")})
	in := input(map[string]map[string]any{"a": policy("*", "s3:GetObject", "s3:PutObject"), "b": policy("*", "sqs:SendMessage")})
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	ev := e.log.get()
	mutations := 0
	for i, name := range ev {
		switch name {
		case "CreateRole", "UpdateTrust", "PutPolicy":
			mutations++
			if i == 0 || ev[i-1] != "guard" {
				t.Fatalf("%s at %d is not right after a guard: %v", name, i, ev)
			}
		}
	}
	if mutations != 3 { // trust + two policies
		t.Fatalf("mutations = %d: %v", mutations, ev)
	}
}

func TestAGuardRefusalStopsTheMutation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	boom := errors.New("lease too short")
	// The engine has its own (real) guard; this one is the step's, right before CreateRole.
	s, err := iam.New(iam.Config{Engine: e.engine(), IAM: e.iam, Guard: func() error { return boom }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy("*", "s3:GetObject")}))
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the guard's error", err)
	}
	if rows := e.ledger(); len(rows) != 1 || rows[0].Status != model.StepFailed {
		t.Fatalf("ledger = %+v", rows) // the guard error is not a step result: verify found nothing applied
	}
	if e.iam.count("CreateRole") != 0 {
		t.Fatal("CreateRole was called after the guard refused")
	}
}

func TestADeployOnlyAddsPermissions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.iam.seed(roleName, []string{"lambda.amazonaws.com"}, config.ManagedBy, map[string]map[string]any{
		"p": policy(secretARN, "s3:GetObject", "s3:PutObject"),
	})
	s := e.steps(e.engine())

	// Dropping s3:PutObject is a removal: rejected before any step or IAM write.
	_, err := s.EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy(secretARN, "s3:GetObject")}))
	var rej *iam.RemovalRejectedError
	if !errors.As(err, &rej) || rej.Count != 1 || !errors.Is(err, iam.ErrRemovalRejected) || !errors.Is(err, planner.ErrIAMRemoval) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), secretARN) || strings.Contains(err.Error(), "s3:putobject") {
		t.Fatalf("the error text carries the removed permission: %v", err)
	}
	if telemetry.ClassifyError(err) != telemetry.ClassValidation {
		t.Fatalf("class = %s", telemetry.ClassifyError(err))
	}
	if len(e.ledger()) != 0 || e.iam.count("PutPolicy") != 0 {
		t.Fatalf("something was written: %+v, %d puts", e.ledger(), e.iam.count("PutPolicy"))
	}

	// Adding one passes, and the old ones stay.
	if _, err := s.EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy(secretARN, "s3:GetObject", "s3:PutObject", "s3:DeleteObject")})); err != nil {
		t.Fatal(err)
	}
	role, _ := e.iam.role(roleName)
	if got := len(role.Policies["p"]["Statement"].([]any)[0].(map[string]any)["Action"].([]any)); got != 3 {
		t.Fatalf("actions = %d", got)
	}
}

func TestAPolicyNotInTheInputIsNeverRemoved(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.iam.seed(roleName, []string{"lambda.amazonaws.com"}, config.ManagedBy, map[string]map[string]any{
		"old": policy("*", "sqs:SendMessage"), "p": policy("*", "s3:GetObject"),
	})
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy("*", "s3:GetObject", "s3:PutObject")})); err != nil {
		t.Fatal(err)
	}
	if role, _ := e.iam.role(roleName); len(role.Policies["old"]) == 0 {
		t.Fatal("a policy outside the input was touched")
	}
}

func TestAllowIAMRemovalRules(t *testing.T) {
	t.Parallel()
	seed := func(e *env) {
		e.iam.seed(roleName, []string{"lambda.amazonaws.com"}, config.ManagedBy, map[string]map[string]any{"p": policy(secretARN, "s3:GetObject", "s3:PutObject")})
	}
	less := map[string]map[string]any{"p": policy(secretARN, "s3:GetObject")}

	t.Run("flag and reason remove", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seed(e)
		in := input(less)
		in.AllowRemoval, in.Reason = true, "retire the put path"
		if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		role, _ := e.iam.role(roleName)
		if got := len(role.Policies["p"]["Statement"].([]any)[0].(map[string]any)["Action"].([]any)); got != 1 {
			t.Fatalf("actions = %d, want the removal applied", got)
		}
	})
	t.Run("the reason is mandatory", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seed(e)
		in := input(less)
		in.AllowRemoval = true
		_, err := e.steps(e.engine()).EnsureIAM(t.Context(), in)
		if !errors.Is(err, planner.ErrIAMReasonRequired) || telemetry.ClassifyError(err) != telemetry.ClassValidation {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a removal-only deploy cannot also change code", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seed(e)
		in := input(less)
		in.AllowRemoval, in.Reason, in.HasCodeChange = true, "x", true
		_, err := e.steps(e.engine()).EnsureIAM(t.Context(), in)
		var rej *iam.RemovalRejectedError
		if !errors.As(err, &rej) || !rej.HasCodeChange || rej.Count != 1 || !errors.Is(err, planner.ErrIAMRemovalOnly) {
			t.Fatalf("err = %v", err)
		}
		if strings.Contains(err.Error(), secretARN) {
			t.Fatalf("the error text carries the removed permission: %v", err)
		}
		if len(e.ledger()) != 0 {
			t.Fatal("a step was written")
		}
	})
}

func TestAnUnmanagedRoleIsRefusedBeforeAnyStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.iam.seed(roleName, []string{"lambda.amazonaws.com"}, "someone-else", map[string]map[string]any{})
	_, err := e.steps(e.engine()).EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy("*", "s3:GetObject")}))
	if !errors.Is(err, iam.ErrRoleNotManaged) || telemetry.ClassifyError(err) != telemetry.ClassValidation {
		t.Fatalf("err = %v", err)
	}
	if len(e.ledger()) != 0 || e.iam.count("PutPolicy")+e.iam.count("UpdateTrust") != 0 {
		t.Fatal("something was written")
	}
}

func TestAnExternalRoleIsNotTouched(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := input(nil)
	in.Role = config.ResourceSpec{Ref: "arn:aws:iam::123456789012:role/shared"}
	res, err := e.steps(e.engine()).EnsureIAM(t.Context(), in)
	if err != nil || res.Seq != 0 {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if len(e.ledger()) != 0 || len(e.iam.calls) != 0 {
		t.Fatalf("an external role caused a step or an AWS call: %v", e.iam.calls)
	}
}

func TestInvalidInputWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := input(nil)
	in.Service = ""
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), in); !errors.Is(err, iam.ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	if _, err := iam.New(iam.Config{}); !errors.Is(err, iam.ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyIAMReadsTheRole(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps(e.engine())
	in := input(map[string]map[string]any{"p": policy("*", "s3:GetObject")})
	verify := s.VerifyIAM(in)
	if ok, _, err := verify(t.Context()); ok || err != nil {
		t.Fatalf("no role: applied = %v, %v", ok, err)
	}
	e.iam.seed(roleName, []string{"lambda.amazonaws.com"}, config.ManagedBy, map[string]map[string]any{"p": policy("*", "s3:GetObject")})
	if ok, _, err := verify(t.Context()); !ok || err != nil {
		t.Fatalf("role as asked: applied = %v, %v", ok, err)
	}
	e.iam.seed(roleName, []string{"lambda.amazonaws.com"}, config.ManagedBy, map[string]map[string]any{"p": policy("*", "s3:GetObject", "s3:PutObject")})
	if ok, _, _ := verify(t.Context()); ok {
		t.Fatal("a different policy counts as applied")
	}
	e.iam.failOn = map[string]error{"GetRole": &smithy.GenericAPIError{Code: "ServiceFailure"}}
	if _, _, err := verify(t.Context()); err == nil {
		t.Fatal("a failed read must be an error, not an answer")
	}
}

// An ambiguous answer (a lost response after the write) is resolved by reading
// the role, and a retry of the step does not duplicate anything.
func TestALostResponseIsVerifiedAgainstTheRole(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.iam.failOn = map[string]error{"CreateRole": &smithy.GenericAPIError{Code: "ServiceFailure", Message: "boom"}}
	in := input(map[string]map[string]any{"p": policy("*", "s3:GetObject")})
	// ServiceFailure is a 5xx class answer: the step is UNKNOWN and verify finds no role.
	_, err := e.steps(e.engine()).EnsureIAM(t.Context(), in)
	if !errors.Is(err, engine.ErrNotApplied) {
		t.Fatalf("err = %v", err)
	}
	rows := e.ledger()
	if len(rows) != 1 || rows[0].Status != model.StepFailed {
		t.Fatalf("ledger = %+v", rows)
	}
	// The retry is a new step after the FAILED one, only with Retry.
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), in); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("without Retry: %v", err)
	}
	in.Retry = true
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.iam.role(roleName); !ok {
		t.Fatal("the retry did not create the role")
	}
}

func TestStepSpanTelemetry(t *testing.T) {
	t.Parallel()
	t.Run("success", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		rec, ctx := telemetrytest.NewRecorder(t)
		if _, err := e.steps(e.engine()).EnsureIAM(ctx, input(map[string]map[string]any{"p": policy(secretARN, "s3:GetObject")})); err != nil {
			t.Fatal(err)
		}
		step := rec.One(t, telemetry.SpanStep)
		step.RequireAttr(t, "step.kind", "ENSURE_IAM")
		step.RequireAttr(t, "step.status", "CONFIRMED")
		step.RequireAttr(t, "step.seq", 1)
		step.RequireNoAttr(t, "error.class")
		if len(rec.Children(step)) != 2 { // intent and confirm
			t.Fatalf("children = %d", len(rec.Children(step)))
		}
		telemetrytest.AssertNoValue(t, rec, secretARN, "sentinel-bucket-7f3a9c1e")
	})
	t.Run("error path", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		rec, ctx := telemetrytest.NewRecorder(t)
		e.iam.failOn = map[string]error{"CreateRole": &smithy.GenericAPIError{Code: "ValidationException", Message: "bad " + secretARN}}
		_, err := e.steps(e.engine()).EnsureIAM(ctx, input(map[string]map[string]any{"p": policy(secretARN, "s3:GetObject")}))
		var failed *engine.StepFailedError
		if !errors.As(err, &failed) {
			t.Fatalf("err = %v", err)
		}
		step := rec.One(t, telemetry.SpanStep)
		step.RequireError(t, telemetry.ClassValidation)
		step.RequireAttr(t, "step.status", "FAILED")
		// The text of the AWS error (it quoted the ARN) is not used.
		telemetrytest.AssertNoValue(t, rec, secretARN, "sentinel-bucket-7f3a9c1e")
	})
}

// The ledger keeps digests, never a policy document or an ARN.
func TestTheLedgerHasNoPolicyContent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy(secretARN, "s3:GetObject")})); err != nil {
		t.Fatal(err)
	}
	for _, row := range e.ledger() {
		if strings.Contains(row.Desired, "sentinel-bucket") || strings.Contains(row.Result, "sentinel-bucket") || !strings.Contains(row.Desired, "sha256:") {
			t.Fatalf("row = %+v", row)
		}
	}
}

// The process dies between two writes of one step: the role is half done, the
// step is not CONFIRMED, and the re-run finishes it without touching what is done.
func TestAFailureBetweenTwoWritesIsFinishedByTheRerun(t *testing.T) {
	t.Parallel()
	in := input(map[string]map[string]any{"a": policy("*", "s3:GetObject"), "b": policy("*", "sqs:SendMessage")})
	ref := newEnv(t)
	if _, err := ref.steps(ref.engine()).EnsureIAM(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	want, _ := ref.iam.role(roleName)

	e := newEnv(t)
	e.iam.failAfter = map[string]int{"PutPolicy": 1}
	e.iam.failOn = map[string]error{"PutPolicy": &smithy.GenericAPIError{Code: "ServiceFailure"}}
	_, err := e.steps(e.engine()).EnsureIAM(t.Context(), in)
	if !errors.Is(err, engine.ErrNotApplied) {
		t.Fatalf("err = %v", err)
	}
	half, _ := e.iam.role(roleName)
	if len(half.Policies) != 1 {
		t.Fatalf("policies after the failure = %d, want a half done role", len(half.Policies))
	}
	in.Retry = true
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.iam.role(roleName); !reflect.DeepEqual(got, want) {
		t.Fatalf("role = %+v, want %+v", got, want)
	}
	if e.iam.count("CreateRole") != 1 {
		t.Fatalf("CreateRole calls = %d, the rerun must not create it again", e.iam.count("CreateRole"))
	}
}

// A role the first attempt created but GetRole does not see yet: the repeated
// CreateRole answers EntityAlreadyExists and the step goes on with our role.
func TestEntityAlreadyExistsOfOurOwnRoleIsTolerated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.iam.seed(roleName, []string{"lambda.amazonaws.com"}, config.ManagedBy, map[string]map[string]any{})
	e.iam.hideRole = 2 // the rule check and EnsureRole's own read
	in := input(map[string]map[string]any{"p": policy("*", "s3:GetObject")})
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	role, _ := e.iam.role(roleName)
	if len(role.Policies["p"]) == 0 {
		t.Fatalf("the policy was not applied: %+v", role)
	}
}

func TestEntityAlreadyExistsOfSomeoneElsesRoleIsNotTolerated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.iam.seed(roleName, []string{"lambda.amazonaws.com"}, "someone-else", map[string]map[string]any{})
	e.iam.hideRole = 2 // the guarded CreateRole then SEES a role of someone else
	_, err := e.steps(e.engine()).EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy("*", "s3:GetObject")}))
	if err == nil {
		t.Fatal("a role of someone else was taken over")
	}
	if role, _ := e.iam.role(roleName); len(role.Policies) != 0 {
		t.Fatal("policies were written to a role that is not ours")
	}
}

// IAM throttles (the production client makes ONE attempt: the engine owns the retries of a mutation) are waited
// out by the engine step like any other AWS throttle: up to 12 attempts with backoff, which is more than the 3
// the SDK retryer gave before (the READS keep the SDK retryer per call, see resources.NewAWSIAMSingleAttempt). N = 3 on every write and N = 11 on each one alone end CONFIRMED with the
// same role the fault-free run makes.
func TestEnsureIAMUnderThrottlingStillCreatesTheRole(t *testing.T) {
	t.Parallel()
	for name, throttle := range map[string]map[string]int{
		"3 on every write": {"CreateRole": 3, "UpdateTrust": 3, "PutPolicy": 3},
		"11 on CreateRole": {"CreateRole": 11},
		"11 on PutPolicy":  {"PutPolicy": 11},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.iam.throttleFirst = throttle
			res, err := e.steps(e.engine()).EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy("*", "s3:GetObject")}))
			if err != nil || res.Status != model.StepConfirmed {
				t.Fatalf("res = %+v err = %v", res, err)
			}
			role, ok := e.iam.role(roleName)
			if !ok || role.ManagedBy != config.ManagedBy || len(role.Policies["p"]) == 0 {
				t.Fatalf("role = %+v", role)
			}
		})
	}
}

// The trust policy goes through the same add/remove rule as the statements: taking a service out of it is a
// removal that needs the flag, and a deploy that carries the flag cannot add one.
func TestTheTrustPolicyFollowsTheIAMRule(t *testing.T) {
	t.Parallel()
	const lambda, edge = "lambda.amazonaws.com", "edgelambda.amazonaws.com"
	pol := map[string]map[string]any{"p": policy(secretARN, "s3:GetObject")}
	seed := func(e *env, trust ...string) { e.iam.seed(roleName, trust, config.ManagedBy, pol) }
	withTrust := func(allow bool, trust ...string) iam.EnsureInput {
		in := input(pol)
		in.Trust = trust
		if allow {
			in.AllowRemoval, in.Reason = true, "retire the edge trust"
		}
		return in
	}

	t.Run("removing a service without the flag is refused before anything is written", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seed(e, lambda, edge)
		_, err := e.steps(e.engine()).EnsureIAM(t.Context(), withTrust(false, lambda))
		var rej *iam.RemovalRejectedError
		if !errors.As(err, &rej) || rej.Count != 1 || !errors.Is(err, planner.ErrIAMRemoval) {
			t.Fatalf("err = %v", err)
		}
		if len(e.ledger()) != 0 || e.iam.count("UpdateTrust") != 0 {
			t.Fatalf("something was written: %+v, %d trust updates", e.ledger(), e.iam.count("UpdateTrust"))
		}
	})
	t.Run("the flag and a reason remove it", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seed(e, lambda, edge)
		if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), withTrust(true, lambda)); err != nil {
			t.Fatal(err)
		}
		if role, _ := e.iam.role(roleName); !slices.Equal(role.Trust, []string{lambda}) {
			t.Fatalf("trust = %v", role.Trust)
		}
	})
	t.Run("a deploy with the flag cannot add a service", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seed(e, lambda)
		_, err := e.steps(e.engine()).EnsureIAM(t.Context(), withTrust(true, lambda, edge))
		if !errors.Is(err, planner.ErrIAMRemovalOnly) || e.iam.count("UpdateTrust") != 0 {
			t.Fatalf("err = %v, %d trust updates", err, e.iam.count("UpdateTrust"))
		}
	})
	t.Run("a normal deploy still adds one", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seed(e, lambda)
		if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), withTrust(false, lambda, edge)); err != nil {
			t.Fatal(err)
		}
		if role, _ := e.iam.role(roleName); len(role.Trust) != 2 {
			t.Fatalf("trust = %v", role.Trust)
		}
	})
}
