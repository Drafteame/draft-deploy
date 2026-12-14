package commands

import (
	"context"
	"errors"
	"strings"
	"testing"

	deploycmd "github.com/Drafteame/draft-deploy/cmd/commands/deploy"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

type countingFactory struct{ dynamo, s3 int }

func (f *countingFactory) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) {
	f.dynamo++
	return nil, nil
}

func (f *countingFactory) NewS3(context.Context) (awsapi.S3, error) {
	f.s3++
	return nil, nil
}

// TestDeployWithoutStateTableIsUnchanged pins the opt-in contract at the level
// K0 can reach: with no state table and no package bucket configured (flag or
// env) Resolve reports the mode disabled, Activate never calls the client
// factory, and the deploy command keeps exactly its pre-recovery local flags.
//
// Real scope: it does NOT run deploy.Exec and does NOT compare deploy output,
// because internal/actions/deploy is not a K0 file. G1 is obliged to wire
// Resolve+Activate at the top of deploy.Exec and to harden this test with an
// injected factory and golden output (see "Obligaciones de G1" in CONTRACTS.md).
func TestDeployWithoutStateTableIsUnchanged(t *testing.T) {
	env := func(string) string { return "" }

	cfg, err := recovery.Resolve(recovery.Config{}, env)
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if cfg.Enabled() {
		t.Fatal("recoverable mode must be disabled without configuration")
	}

	f := &countingFactory{}
	clients, err := recovery.Activate(t.Context(), cfg, f)
	if err != nil {
		t.Fatalf("Activate() error = %v", err)
	}
	if clients != nil {
		t.Fatal("Activate() must return no clients when disabled")
	}
	if f.dynamo != 0 || f.s3 != 0 {
		t.Fatalf("clients instantiated while disabled: dynamodb=%d s3=%d", f.dynamo, f.s3)
	}

	// The deploy command must not gain, lose or rename any local flag: the
	// recovery switches are root persistent flags, not deploy flags. The two
	// reauthorize flags are a deliberate addition (G1-B, L4 point 3): they belong
	// to deploy because they say why THIS package may deploy over a newer generation.
	// --adopt-drift and --reason (R5) are the other one: they say why what AWS holds
	// is the starting point of THIS deploy. All of them are refused before any AWS call
	// unless the recoverable mode is on (internal/actions/deploy tests). So is
	// --wait-busy and --allow-older (DEV-1019: the lease wait and the ordering of commits), --allow-iam-removal (it shares --reason), --parallel-deploys (it sizes the limiter), and --concurrency / --rollout-watch-seconds / --rollout-traffic-lookback-seconds, and --safe-deploy (it turns the dev and feature watch back on).
	// --allow-route-removal is the exception: it shares --reason too but works in both modes, because the HTTP API guard runs in both; only its OP audit is recoverable-only.
	wantDeployFlags := []string{
		"reauthorize", "reauthorize-reason", "reonboard", "adopt-drift", "reason", "allow-iam-removal", "allow-route-removal", "parallel-deploys", "wait-busy", "allow-older", "concurrency", "safe-deploy", "rollout-watch-seconds", "rollout-traffic-lookback-seconds",
		"dry-run", "function", "keep-versions", "parallel", "profile",
		"rollout", "rollout-bake-seconds", "rollout-error-threshold",
		"rollout-evaluation-seconds", "rollout-metrics-delay-seconds",
		"rollout-min-invocations", "rollout-step-seconds", "rollout-steps",
		"service-dir", "service-name", "source", "stage",
	}
	usages := deploycmd.GetCmd().Flags().FlagUsages()
	got := 0
	for _, line := range strings.Split(usages, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "-") {
			got++
		}
	}
	if got != len(wantDeployFlags) {
		t.Fatalf("deploy has %d local flags, want %d", got, len(wantDeployFlags))
	}
	for _, name := range wantDeployFlags {
		if deploycmd.GetCmd().Flags().Lookup(name) == nil {
			t.Fatalf("deploy lost flag --%s", name)
		}
	}
}

func TestResolveRequiresBothSettings(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	cases := []struct {
		name    string
		flags   recovery.Config
		env     map[string]string
		want    recovery.Config
		wantErr bool
	}{
		{name: "both from env", env: map[string]string{recovery.EnvStateTable: "t", recovery.EnvPackageBucket: "b"}, want: recovery.Config{StateTable: "t", PackageBucket: "b"}},
		{name: "flag wins over env", flags: recovery.Config{StateTable: "ft", PackageBucket: "fb"}, env: map[string]string{recovery.EnvStateTable: "t", recovery.EnvPackageBucket: "b"}, want: recovery.Config{StateTable: "ft", PackageBucket: "fb"}},
		{name: "mixed flag and env", flags: recovery.Config{StateTable: "ft"}, env: map[string]string{recovery.EnvPackageBucket: "b"}, want: recovery.Config{StateTable: "ft", PackageBucket: "b"}},
		{name: "only table", env: map[string]string{recovery.EnvStateTable: "t"}, wantErr: true},
		{name: "only bucket", flags: recovery.Config{PackageBucket: "b"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := recovery.Resolve(tc.flags, env(tc.env))
			if tc.wantErr {
				if !errors.Is(err, recovery.ErrIncompleteConfig) {
					t.Fatalf("error = %v, want ErrIncompleteConfig", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("Resolve() = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestActivateBuildsClientsOnlyWhenEnabled(t *testing.T) {
	t.Parallel()
	f := &countingFactory{}
	clients, err := recovery.Activate(t.Context(), recovery.Config{StateTable: "t", PackageBucket: "b"}, f)
	if err != nil || clients == nil {
		t.Fatalf("Activate() = %v, %v", clients, err)
	}
	if f.dynamo != 1 || f.s3 != 1 {
		t.Fatalf("dynamo=%d s3=%d, want 1 each", f.dynamo, f.s3)
	}
}

// TestRecoveryCommandsAreRegistered only checks registration. It deliberately
// does not run the commands: once a task fills its command in, running it would
// execute real work, and each owner tests its own command (a command that is
// still a stub must return recovery.ErrNotImplemented, see the stub files).
// Subtests are sequential: cobra's Find mutates shared flag sets.
func TestRecoveryCommandsAreRegistered(t *testing.T) {
	for _, name := range []string{"prepare", "status", "cancel", "takeover", "resume", "rollback", "revert", "adopt", "reauthorize"} {
		t.Run(name, func(t *testing.T) {
			c, _, err := GetCmd().Find([]string{name})
			if err != nil || c.Name() != name {
				t.Fatalf("command %q not registered: %v", name, err)
			}
			if c.RunE == nil {
				t.Fatalf("command %q has no RunE", name)
			}
		})
	}
}

func TestResolveBucketNeedsNoStateTable(t *testing.T) {
	t.Parallel()
	env := map[string]string{recovery.EnvPackageBucket: "from-env"}
	getenv := func(k string) string { return env[k] }

	if got := recovery.ResolveBucket(recovery.Config{}, getenv); got != "from-env" {
		t.Fatalf("env bucket = %q, want from-env", got)
	}
	if got := recovery.ResolveBucket(recovery.Config{PackageBucket: " from-flag "}, getenv); got != "from-flag" {
		t.Fatalf("flag must win and be trimmed, got %q", got)
	}
	if got := recovery.ResolveBucket(recovery.Config{}, func(string) string { return "" }); got != "" {
		t.Fatalf("no bucket configured = %q, want empty", got)
	}
}

func TestResolveRequestID(t *testing.T) {
	t.Parallel()
	env := map[string]string{recovery.EnvRequestID: "from-env"}
	getenv := func(k string) string { return env[k] }

	if got := recovery.ResolveRequestID(recovery.Config{}, getenv); got != "from-env" {
		t.Fatalf("env request id = %q, want from-env", got)
	}
	if got := recovery.ResolveRequestID(recovery.Config{RequestID: " from-flag "}, getenv); got != "from-flag" {
		t.Fatalf("flag must win and be trimmed, got %q", got)
	}
	if got := recovery.ResolveRequestID(recovery.Config{}, func(string) string { return "" }); got != "" {
		t.Fatalf("no request id = %q, want empty", got)
	}
}

func TestRootDeclaresOptInFlags(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"state-table", "package-bucket", "request-id"} {
		if GetCmd().PersistentFlags().Lookup(name) == nil {
			t.Fatalf("root is missing persistent flag --%s", name)
		}
	}
}
