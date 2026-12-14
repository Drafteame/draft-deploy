package rollback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	g1run "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// run executes the command with the given args and environment and a newDeps that records its calls.
func execute(t *testing.T, env map[string]string, args ...string) (stdout string, built int, err error) {
	t.Helper()
	for _, k := range []string{"GITHUB_REPOSITORY", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"} {
		t.Setenv(k, env[k])
	}
	old := newDeps
	t.Cleanup(func() { newDeps = old })
	newDeps = func(context.Context, options) (deps, error) {
		built++
		return deps{}, errors.New("no deps in a test")
	}
	cmd := newCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	return out.String(), built, err
}

func TestRollbackCommandFlags(t *testing.T) {
	cmd := newCmd()
	for name, def := range map[string]string{
		"service-name": "", "service-dir": "", "stage": "dev", "account": "", "region": "", "profile": "", "repo": "", "run-id": "0",
		"run-attempt": "0", "alias": "live", "accept-irreversible": "false", "skip-healthcheck": "false",
	} {
		f := cmd.Flags().Lookup(name)
		if f == nil || f.DefValue != def {
			t.Fatalf("flag --%s = %+v, want default %q", name, f, def)
		}
	}
	if GetCmd().Use != "rollback" || GetCmd().Short == "" {
		t.Fatalf("command = %+v", GetCmd())
	}
}

func TestRollbackCommandNeedsTheServiceAndWhoIAm(t *testing.T) {
	if _, built, err := execute(t, nil); err == nil || built != 0 {
		t.Fatalf("no --service-name: err = %v, built = %d", err, built)
	}
	_, built, err := execute(t, nil, "--service-name", "svc")
	if err == nil || !strings.Contains(err.Error(), "--repo, --run-id and --run-attempt") || built != 0 {
		t.Fatalf("err = %v, built = %d: without a run identity no AWS client may be built", err, built)
	}
	_, built, err = execute(t, map[string]string{"GITHUB_REPOSITORY": "Drafteame/x", "GITHUB_RUN_ID": "12", "GITHUB_RUN_ATTEMPT": "1"}, "--service-name", "svc")
	if err == nil || !strings.Contains(err.Error(), "no deps in a test") || built != 1 {
		t.Fatalf("err = %v, built = %d, want the deps to be built once the identity is known", err, built)
	}
}

func TestRollbackExitCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 0},
		{fmt.Errorf("x: %w", recoverpkg.ErrRollbackBusy), 5},
		{fmt.Errorf("x: %w", store.ErrLeaseLost), 4},
		{&recoverpkg.RollbackBlockedError{Reason: model.BlockDrift, Cause: errors.New("boom")}, 2},
		{&recoverpkg.UnhealthyError{OpID: "op", Functions: []string{"f: function error Unhandled"}}, 6},
		{recoverpkg.ErrNothingToRollback, 1},
		{&recoverpkg.FinalOpError{OpID: "op", Status: model.OpFailed}, 1},
		{recoverpkg.ErrRollbackIrreversible, 1},
		{errors.New("other"), 1},
	} {
		if got := exitCodeFor(tc.err); got != tc.want {
			t.Errorf("exit code of %v = %d, want %d", tc.err, got, tc.want)
		}
	}
}

// One table for CI: the codes of this command are those of a recoverable deploy, and a busy
// service is never 3 (g1run.ExitNotDeployed, "rolled back / not live").
func TestExitCodesMatchRun(t *testing.T) {
	if ExitFailed != g1run.ExitFailed || ExitBlocked != g1run.ExitBlocked || ExitInProgress != g1run.ExitInProgress || ExitBusy != g1run.ExitBusy {
		t.Fatalf("codes %d/%d/%d/%d differ from run's %d/%d/%d/%d", ExitFailed, ExitBlocked, ExitInProgress, ExitBusy,
			g1run.ExitFailed, g1run.ExitBlocked, g1run.ExitInProgress, g1run.ExitBusy)
	}
	// 6 is this command's own: it must not collide with any code of G1's table (0..5).
	for _, c := range []int{g1run.ExitOK, g1run.ExitFailed, g1run.ExitBlocked, g1run.ExitNotDeployed, g1run.ExitInProgress, g1run.ExitBusy} {
		if c == ExitRollbackUnhealthy {
			t.Fatalf("ExitRollbackUnhealthy %d collides with G1's table", c)
		}
	}
	for _, e := range []error{recoverpkg.ErrRollbackBusy, recoverpkg.ErrRunStillActive, recoverpkg.ErrLeaseNotExpired} {
		if exitCodeFor(fmt.Errorf("%w: %w", recoverpkg.ErrRollbackBusy, e)) == g1run.ExitNotDeployed {
			t.Fatalf("a busy service must never exit %d", g1run.ExitNotDeployed)
		}
	}
}

func TestRollbackReportSaysWhatHappenedAndWhatItLeaves(t *testing.T) {
	var out bytes.Buffer
	report(&out, &options{Service: "svc", Stage: "dev"}, recoverpkg.RollbackResult{
		OpID: "op-9", Status: model.OpRolledBack, ClosedGeneration: 4, Resumed: true,
		Restored: []string{"svc-dev-a"}, Unhealthy: []string{"svc-dev-a: function error Unhandled"}, Deleted: []string{"svc-dev-c"}, Warnings: []string{"the IAM permissions the deploy added stay"},
	})
	for _, want := range []string{"ROLLED_BACK (generation 4)", "Healthcheck FAILED after the rollback: svc-dev-a: function error Unhandled", "finished a rollback that had been cut", "svc-dev-a", "svc-dev-c", "Warning: the IAM permissions"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("report %q lacks %q", out.String(), want)
		}
	}
	out.Reset()
	report(&out, &options{Service: "svc", Stage: "dev"}, recoverpkg.RollbackResult{OpID: "op-9", BlockReason: model.BlockAWSResultUnknown, BlockStep: 6})
	if !strings.Contains(out.String(), "BLOCKED (AWS_RESULT_UNKNOWN, step 6)") {
		t.Fatalf("report %q", out.String())
	}
	out.Reset()
	report(&out, &options{}, recoverpkg.RollbackResult{})
	if out.Len() != 0 {
		t.Fatalf("a refusal before any operation prints nothing, got %q", out.String())
	}
}

// The healthcheck comes from the service config, as deploy reads it; --skip-healthcheck never reads it.
func TestRollbackLoadsTheHealthcheckFromTheService(t *testing.T) {
	env := map[string]string{"GITHUB_REPOSITORY": "Drafteame/x", "GITHUB_RUN_ID": "12", "GITHUB_RUN_ATTEMPT": "1"}
	oldLoad, oldRun := loadHealth, rollbackFn
	t.Cleanup(func() { loadHealth, rollbackFn = oldLoad, oldRun })
	var got recoverpkg.RollbackInput
	rollbackFn = func(_ context.Context, _ recoverpkg.RollbackDeps, in recoverpkg.RollbackInput) (recoverpkg.RollbackResult, error) {
		got = in
		return recoverpkg.RollbackResult{}, nil
	}
	loads := 0
	loadHealth = func(_ context.Context, o options, account, region string) (map[string]alias.Health, []string) {
		loads++
		if o.ServiceDir != "./svc" || o.Stage != "dev" || account != "123" || region != "us-east-1" {
			t.Errorf("loadHealth got %+v %s %s", o, account, region)
		}
		return map[string]alias.Health{"svc-dev-a": {Enabled: true, RequireHTTPStatus: true}}, []string{"[ghost] source not found"}
	}
	run := func(args ...string) (string, error) {
		for _, k := range []string{"GITHUB_REPOSITORY", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"} {
			t.Setenv(k, env[k])
		}
		oldDeps := newDeps
		t.Cleanup(func() { newDeps = oldDeps })
		newDeps = func(context.Context, options) (deps, error) { return deps{Account: "123", Region: "us-east-1"}, nil }
		cmd := newCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(t.Context())
		return out.String(), err
	}
	out, err := run("--service-name", "svc", "--service-dir", "./svc")
	if err != nil || loads != 1 {
		t.Fatalf("err = %v, loads = %d", err, loads)
	}
	if h := got.FunctionHealth["svc-dev-a"]; !h.Enabled || !h.RequireHTTPStatus || got.SkipHealthcheck {
		t.Fatalf("input = %+v: the configured healthcheck must reach the rollback", got)
	}
	if !strings.Contains(out, "Warning: healthcheck source: [ghost] source not found") {
		t.Fatalf("output %q lacks the problem reading the service", out)
	}
	if _, err := run("--service-name", "svc", "--service-dir", "./svc", "--skip-healthcheck"); err != nil || loads != 1 || !got.SkipHealthcheck || got.FunctionHealth != nil {
		t.Fatalf("--skip-healthcheck read the service config (loads = %d) or ignored the flag: %+v", loads, got)
	}
}
