package deploy

import (
	"context"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

func managedRoleService(ref string) *config.ServiceConfig {
	return &config.ServiceConfig{Name: "svc", Stage: "dev", Resources: &config.ResourcesConfig{
		Role: &config.RoleConfig{Resource: config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "role", Ref: ref}, TrustServices: []string{"lambda.amazonaws.com"}},
	}}
}

func iamRun(opts Options, svc *config.ServiceConfig) recoveryRun {
	return recoveryRun{opts: opts, cfg: awssdk.Config{Region: "us-east-1"}, accountID: "123456789012", svcCfg: svc, policy: &deployer.RolloutConfig{}}
}

// --allow-iam-removal --reason reach run.Input (AllowIAMRemoval, IAMReason: trimmed) and
// without the flag the input carries neither.
func TestInputCarriesTheIAMRemoval(t *testing.T) {
	r := &Recovery{Getenv: adoptEnv(nil)}
	owner := store.Owner{Name: "1/1/x", RunID: "1/1"}
	in, err := r.input(t.Context(), iamRun(Options{AllowIAMRemoval: true, AdoptReason: "  drop s3:Put, unused since v12  "}, managedRoleService("")), owner, 1, "req")
	if err != nil || !in.AllowIAMRemoval || in.IAMReason != "drop s3:Put, unused since v12" {
		t.Fatalf("input %v %q err %v", in.AllowIAMRemoval, in.IAMReason, err)
	}
	if in, err = r.input(t.Context(), iamRun(Options{}, managedRoleService("")), owner, 1, "req"); err != nil || in.AllowIAMRemoval || in.IAMReason != "" {
		t.Fatalf("no flag: %v %q err %v", in.AllowIAMRemoval, in.IAMReason, err)
	}
}

// The flag is refused (SPEC L5: it needs a reason) and, since the IAM rule is what keeps
// the deploy to removals only, also when the rule cannot run.
func TestInputRefusesAnIncompleteIAMRemoval(t *testing.T) {
	for name, tc := range map[string]struct {
		opts Options
		svc  *config.ServiceConfig
		want string
	}{
		"no reason":       {Options{AllowIAMRemoval: true}, managedRoleService(""), "needs --reason"},
		"blank reason":    {Options{AllowIAMRemoval: true, AdoptReason: "  "}, managedRoleService(""), "needs --reason"},
		"newline":         {Options{AllowIAMRemoval: true, AdoptReason: "a\nb"}, managedRoleService(""), "single line"},
		"with adopt":      {Options{AllowIAMRemoval: true, AdoptDrift: true, AdoptReason: "x"}, managedRoleService(""), "cannot be combined"},
		"no managed role": {Options{AllowIAMRemoval: true, AdoptReason: "x"}, &config.ServiceConfig{Name: "svc", Stage: "dev"}, "managed IAM role"},
		"role by ARN":     {Options{AllowIAMRemoval: true, AdoptReason: "x"}, managedRoleService("arn:aws:iam::1:role/r"), "managed IAM role"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := (&Recovery{Getenv: adoptEnv(nil)}).input(t.Context(), iamRun(tc.opts, tc.svc), store.Owner{Name: "1/1/x", RunID: "1/1"}, 1, "req")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// --reason on its own still means nothing (and --allow-iam-removal gives it a meaning).
func TestReasonAloneIsStillRefused(t *testing.T) {
	_, err := (&Recovery{Getenv: adoptEnv(nil)}).adoptDriftArgs(Options{AdoptReason: "x"})
	if err == nil || !strings.Contains(err.Error(), "--adopt-drift, --allow-iam-removal or --allow-route-removal") {
		t.Fatalf("err = %v", err)
	}
	if got, err := (&Recovery{Getenv: adoptEnv(nil)}).adoptDriftArgs(Options{AllowIAMRemoval: true, AdoptReason: "x"}); err != nil || got != nil {
		t.Fatalf("with --allow-iam-removal --reason is not an adopt: %+v %v", got, err)
	}
}

// Pattern F15: --allow-iam-removal (or its reason) in the classic mode is refused before
// ANY dependency is touched.
func TestAllowIAMRemovalWithoutRecoveryFailsBeforeAnyCall(t *testing.T) {
	deps := Deps{LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) {
		t.Fatal("a dependency was called before the refusal")
		return awssdk.Config{}, nil
	}}
	err := ExecWith(t.Context(), Options{AllowIAMRemoval: true, AdoptReason: "x"}, deps)
	if err == nil || !strings.Contains(err.Error(), "--allow-iam-removal needs --state-table and --package-bucket") {
		t.Fatalf("err = %v", err)
	}
}

// In the recoverable mode a refused combination reaches no client, `prepare` or deploy, and
// a valid one reaches run.Deploy with the flags in the Input.
func TestExecPassesTheIAMRemovalToTheDeploy(t *testing.T) {
	for name, opts := range map[string]Options{
		"no reason":  {AllowIAMRemoval: true},
		"with adopt": {AllowIAMRemoval: true, AdoptDrift: true, AdoptReason: "x"},
	} {
		c := &adoptCalls{}
		err := adoptHook(c, adoptEnv(nil), nil).exec(context.Background(), recovery.Config{StateTable: "t", PackageBucket: "b"}, iamRun(opts, managedRoleService("")))
		if err == nil || len(c.order) != 0 || c.factory != 0 {
			t.Errorf("%s: err %v calls %v factory %d", name, err, c.order, c.factory)
		}
	}

	c := &adoptCalls{}
	h := adoptHook(c, adoptEnv(nil), nil)
	var got run.Input
	inner := h.Deploy
	h.Deploy = func(ctx context.Context, d run.Deps, in run.Input) (run.Report, error) {
		got = in
		return inner(ctx, d, in)
	}
	if err := h.exec(context.Background(), recovery.Config{StateTable: "t", PackageBucket: "b"}, iamRun(Options{AllowIAMRemoval: true, AdoptReason: "unused"}, managedRoleService(""))); err != nil {
		t.Fatal(err)
	}
	if !got.AllowIAMRemoval || got.IAMReason != "unused" || strings.Join(c.order, ",") != "package,deploy" {
		t.Fatalf("input %v %q, order %v", got.AllowIAMRemoval, got.IAMReason, c.order)
	}

	// Without the flag the deploy is as before.
	c = &adoptCalls{}
	h = adoptHook(c, adoptEnv(nil), nil)
	inner = h.Deploy
	h.Deploy = func(ctx context.Context, d run.Deps, in run.Input) (run.Report, error) {
		got = in
		return inner(ctx, d, in)
	}
	if err := h.exec(context.Background(), recovery.Config{StateTable: "t", PackageBucket: "b"}, iamRun(Options{}, managedRoleService(""))); err != nil || got.AllowIAMRemoval || got.IAMReason != "" {
		t.Fatalf("no flag: err %v input %v %q", err, got.AllowIAMRemoval, got.IAMReason)
	}
}

// DEV-904: the actor that signs the reason in the OP is a hash of the CI actor, never the login; without a CI actor it
// is the role operator.
func TestInputSignsTheIAMRemovalWithAHashOrARole(t *testing.T) {
	owner := store.Owner{Name: "1/1/x", RunID: "1/1"}
	opts := Options{AllowIAMRemoval: true, AdoptReason: "drop s3:Put"}

	in, err := (&Recovery{Getenv: adoptEnv(map[string]string{"GITHUB_ACTOR": "octocat"})}).input(t.Context(), iamRun(opts, managedRoleService("")), owner, 1, "req")
	if err != nil || !strings.HasPrefix(in.IAMActor.String(), "sha256:") || strings.Contains(in.IAMActor.String(), "octocat") {
		t.Fatalf("actor %q err %v, want a hash that does not contain the login", in.IAMActor, err)
	}
	in, err = (&Recovery{Getenv: func(string) string { return "" }}).input(t.Context(), iamRun(opts, managedRoleService("")), owner, 1, "req")
	if err != nil || in.IAMActor.String() != "role:operator" {
		t.Fatalf("actor %q err %v, want role:operator", in.IAMActor, err)
	}
}

// The log line names the actor that is stored (the hash), never the login.
func TestIAMRemovalLogLineNamesTheStoredActor(t *testing.T) {
	actor := telemetry.ActorHash("octocat")
	line := iamRemovalLogLine(actor, "drop s3:Put")
	if !strings.Contains(line, "actor="+actor.String()) || strings.Contains(line, "octocat") || !strings.Contains(line, `reason="drop s3:Put"`) {
		t.Fatalf("line = %q", line)
	}
}
