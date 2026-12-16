package iam_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/iam"
)

const (
	liveRole    = "LiveStatsLambdaRole-dev"
	xrayARN     = "arn:aws:iam::aws:policy/AWSXrayWriteOnlyAccess"
	vpcARN      = "arn:aws:iam::aws:policy/service-role/AWSLambdaVPCAccessExecutionRole"
	extraARN    = "arn:aws:iam::aws:policy/AmazonS3ReadOnlyAccess"
	adoptPolicy = "inline"
)

func adoptInput() iam.EnsureInput {
	in := input(map[string]map[string]any{adoptPolicy: policy("*", "sqs:SendMessage")})
	in.Role.RoleName = liveRole
	in.Role.ManagedPolicyArns = []string{xrayARN, vpcARN}
	return in
}

func seedLive(e *env, managedBy string, managed ...string) {
	e.iam.seed(liveRole, []string{"lambda.amazonaws.com"}, managedBy, map[string]map[string]any{adoptPolicy: policy("*", "sqs:SendMessage")})
	e.iam.roles[liveRole].ManagedPolicies = managed
}

func writes(e *env) int {
	return e.iam.count("CreateRole") + e.iam.count("UpdateTrust") + e.iam.count("PutPolicy") +
		e.iam.count("AttachManagedPolicy") + e.iam.count("DetachManagedPolicy")
}

func TestEnsureIAMAdoptsATaggedRoleByItsExactNameWithoutWriting(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	seedLive(e, config.ManagedBy, xrayARN, vpcARN)
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), adoptInput()); err != nil {
		t.Fatal(err)
	}
	if n := writes(e); n != 0 {
		t.Fatalf("%d write calls against a role that already matches", n)
	}
	if _, ok := e.iam.role(roleName); ok {
		t.Fatalf("a role named %s was created next to the adopted one", roleName)
	}
}

func TestEnsureIAMRefusesAnUntaggedRoleWithAnExactName(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	seedLive(e, "", xrayARN, vpcARN)
	_, err := e.steps(e.engine()).EnsureIAM(t.Context(), adoptInput())
	if !errors.Is(err, iam.ErrRoleNotManaged) {
		t.Fatalf("err = %v", err)
	}
	if writes(e) != 0 || len(e.ledger()) != 0 {
		t.Fatal("something was written")
	}
}

func TestEnsureIAMAttachesAMissingManagedPolicyAndOnlyThat(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	seedLive(e, config.ManagedBy, xrayARN)
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), adoptInput()); err != nil {
		t.Fatal(err)
	}
	role, _ := e.iam.role(liveRole)
	if e.iam.count("AttachManagedPolicy") != 1 || !slices.Contains(role.ManagedPolicies, vpcARN) || len(role.ManagedPolicies) != 2 {
		t.Fatalf("attaches=%d managed=%v", e.iam.count("AttachManagedPolicy"), role.ManagedPolicies)
	}
	if writes(e) != 1 {
		t.Fatalf("%d write calls, want only the attach", writes(e))
	}
}

func TestEnsureIAMNeverDetachesAnUndeclaredManagedPolicyWithoutTheFlag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	seedLive(e, config.ManagedBy, xrayARN, vpcARN, extraARN)
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), adoptInput()); err != nil {
		t.Fatal(err)
	}
	role, _ := e.iam.role(liveRole)
	if e.iam.count("DetachManagedPolicy") != 0 || !slices.Contains(role.ManagedPolicies, extraARN) {
		t.Fatalf("managed=%v", role.ManagedPolicies)
	}
}

func TestDetachingAManagedPolicyNeedsAllowIAMRemovalAndAReason(t *testing.T) {
	t.Parallel()
	t.Run("without a reason nothing is detached", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seedLive(e, config.ManagedBy, xrayARN, vpcARN, extraARN)
		in := adoptInput()
		in.AllowRemoval = true
		_, err := e.steps(e.engine()).EnsureIAM(t.Context(), in)
		if !errors.Is(err, planner.ErrIAMReasonRequired) || writes(e) != 0 {
			t.Fatalf("err=%v writes=%d", err, writes(e))
		}
	})
	t.Run("with the flag and a reason the undeclared one is detached", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		seedLive(e, config.ManagedBy, xrayARN, vpcARN, extraARN)
		in := adoptInput()
		in.AllowRemoval, in.Reason = true, "retire the S3 read access"
		if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		role, _ := e.iam.role(liveRole)
		if e.iam.count("DetachManagedPolicy") != 1 || slices.Contains(role.ManagedPolicies, extraARN) || len(role.ManagedPolicies) != 2 {
			t.Fatalf("managed=%v", role.ManagedPolicies)
		}
	})
}

func TestEmptyRoleNameKeepsTheServiceStageNameForTheStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps(e.engine()).EnsureIAM(t.Context(), input(map[string]map[string]any{"p": policy("*", "s3:GetObject")})); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.iam.role(roleName); !ok {
		t.Fatalf("role %s was not created", roleName)
	}
}
