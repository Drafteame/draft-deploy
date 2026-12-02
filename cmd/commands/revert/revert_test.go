package revert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	g1run "github.com/Drafteame/draft-deploy/internal/recovery/run"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

var ciEnv = map[string]string{"GITHUB_REPOSITORY": "Drafteame/x", "GITHUB_RUN_ID": "12", "GITHUB_RUN_ATTEMPT": "1"}

// execute runs the command with the given args and environment and a newDeps that records its calls.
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

func TestRevertCommandFlags(t *testing.T) {
	cmd := newCmd()
	for name, def := range map[string]string{
		"service-name": "", "service-dir": "", "stage": "dev", "account": "", "region": "", "profile": "", "repo": "", "run-id": "0",
		"run-attempt": "0", "alias": "live", "function": "", "to-generation": "0", "to-sha": "", "skip-healthcheck": "false",
	} {
		f := cmd.Flags().Lookup(name)
		if f == nil || f.DefValue != def {
			t.Fatalf("flag --%s = %+v, want default %q", name, f, def)
		}
	}
	if GetCmd().Use != "revert" || GetCmd().Short == "" {
		t.Fatalf("command = %+v", GetCmd())
	}
}

func TestRevertCommandNeedsTheServiceAndWhoIAm(t *testing.T) {
	if _, built, err := execute(t, nil); err == nil || built != 0 {
		t.Fatalf("no --service-name: err = %v, built = %d", err, built)
	}
	_, built, err := execute(t, nil, "--service-name", "svc")
	if err == nil || !strings.Contains(err.Error(), "--repo, --run-id and --run-attempt") || built != 0 {
		t.Fatalf("err = %v, built = %d: without a run identity no AWS client may be built", err, built)
	}
	_, built, err = execute(t, ciEnv, "--service-name", "svc")
	if err == nil || !strings.Contains(err.Error(), "no deps in a test") || built != 1 {
		t.Fatalf("err = %v, built = %d, want the deps to be built once the identity is known", err, built)
	}
}

func TestRevertCommandTargetsAreMutuallyExclusive(t *testing.T) {
	_, built, err := execute(t, ciEnv, "--service-name", "svc", "--to-generation", "2", "--to-sha", strings.Repeat("a", 40))
	if err == nil || !strings.Contains(err.Error(), "none of the others can be") || built != 0 {
		t.Fatalf("err = %v, built = %d: two targets must be refused before anything is built", err, built)
	}
}

func TestRevertExitCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 0},
		{fmt.Errorf("x: %w", recoverpkg.ErrRevertBusy), 5},
		{fmt.Errorf("x: %w", store.ErrLeaseLost), 4},
		{&recoverpkg.RevertBlockedError{Reason: model.BlockDrift, Cause: errors.New("boom")}, 2},
		{&recoverpkg.RevertUnhealthyError{OpID: "op", Functions: []string{"f: function error Unhandled"}}, 6},
		{&recoverpkg.RevertRefusedError{OpID: "op", Target: 3, Problems: []string{"function f: version 1 no longer exists in Lambda"}}, 1},
		{recoverpkg.ErrRevertTarget, 1},
		{recoverpkg.ErrRevertInput, 1},
		{errors.New("other"), 1},
	} {
		if got := exitCodeFor(tc.err); got != tc.want {
			t.Errorf("exit code of %v = %d, want %d", tc.err, got, tc.want)
		}
	}
}

// One table for CI: the codes of this command are those of rollback and of a recoverable deploy.
func TestExitCodesAreThoseOfRollbackAndRun(t *testing.T) {
	if ExitFailed != g1run.ExitFailed || ExitBlocked != g1run.ExitBlocked || ExitInProgress != g1run.ExitInProgress || ExitBusy != g1run.ExitBusy || ExitRevertUnhealthy != 6 {
		t.Fatalf("codes %d/%d/%d/%d/%d differ from run's %d/%d/%d/%d and 6", ExitFailed, ExitBlocked, ExitInProgress, ExitBusy, ExitRevertUnhealthy,
			g1run.ExitFailed, g1run.ExitBlocked, g1run.ExitInProgress, g1run.ExitBusy)
	}
	if exitCodeFor(fmt.Errorf("%w: %w", recoverpkg.ErrRevertBusy, recoverpkg.ErrLeaseNotExpired)) == g1run.ExitNotDeployed {
		t.Fatalf("a busy service must never exit %d", g1run.ExitNotDeployed)
	}
}

// The help is where an operator reads, under pressure, what revert leaves alone.
func TestRevertHelpSaysWhatItDoesNotRevert(t *testing.T) {
	help := newCmd().Long
	for _, want := range []string{
		"WHAT REVERT DOES NOT REVERT", "IAM permissions", "triggers", "event source mappings, filters and batch sizes",
		"HTTP API", "routes, integrations and stage", "outside the version", "data or schema changes", "functions created after the target generation",
		"--to-generation", "--to-sha", "Exit codes", "run the same command again",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

func TestRevertReportSaysWhatHappenedAndWhatItLeaves(t *testing.T) {
	var out bytes.Buffer
	report(&out, &options{Service: "svc", Stage: "dev"}, recoverpkg.RevertResult{
		OpID: "op-9", Status: model.OpSucceeded, ToGeneration: 3, ClosedGeneration: 6, Resumed: true,
		Moved: []string{"svc-dev-a"}, AlreadyThere: []string{"svc-dev-b"}, Unhealthy: []string{"svc-dev-a: function error Unhandled"},
		Warnings: []string{"generation 5 (DEPLOY op-5) synchronized the triggers of svc-dev-a"}, Notes: []string{"the baseline of generation 3 records functions"},
	})
	for _, want := range []string{
		"Reverted svc/dev to generation 3: operation op-9 is SUCCEEDED (new generation 6)", "finished a revert that had been cut",
		"moved to their target version: svc-dev-a", "already on their target version: svc-dev-b",
		"Healthcheck FAILED after the revert: svc-dev-a: function error Unhandled", "Warning: generation 5 (DEPLOY op-5) synchronized the triggers",
		"Note: the baseline of generation 3", "Not reverted: IAM permissions", "triggers", "the HTTP API", "functions created after the target generation",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("report %q lacks %q", out.String(), want)
		}
	}
	out.Reset()
	report(&out, &options{Service: "svc", Stage: "dev"}, recoverpkg.RevertResult{OpID: "op-9", BlockReason: model.BlockAWSResultUnknown, BlockStep: 6})
	if !strings.Contains(out.String(), "BLOCKED (AWS_RESULT_UNKNOWN, step 6)") || strings.Contains(out.String(), "Not reverted") {
		t.Fatalf("report %q", out.String())
	}
	out.Reset()
	report(&out, &options{Service: "svc", Stage: "dev"}, recoverpkg.RevertResult{OpID: "op-9", ToGeneration: 3, Refused: []string{"function svc-dev-b: version 1 no longer exists in Lambda"}})
	if !strings.Contains(out.String(), "REFUSED before moving anything") || !strings.Contains(out.String(), "svc-dev-b: version 1") {
		t.Fatalf("report %q", out.String())
	}
	out.Reset()
	report(&out, &options{}, recoverpkg.RevertResult{})
	if out.Len() != 0 {
		t.Fatalf("a refusal before any operation prints nothing, got %q", out.String())
	}
}

// The input of Revert is what the flags say, the healthcheck is the one of the service (deploy's own
// calculation) and --skip-healthcheck never reads the service config.
func TestRevertCommandPassesTheTargetAndTheHealthcheck(t *testing.T) {
	oldLoad, oldRun := loadHealth, revertFn
	t.Cleanup(func() { loadHealth, revertFn = oldLoad, oldRun })
	var got recoverpkg.RevertInput
	revertFn = func(_ context.Context, _ recoverpkg.RevertDeps, in recoverpkg.RevertInput) (recoverpkg.RevertResult, error) {
		got = in
		return recoverpkg.RevertResult{}, nil
	}
	loads := 0
	loadHealth = func(_ context.Context, o options, account, region string) (map[string]alias.Health, []string) {
		loads++
		if o.ServiceDir != "./svc" || o.Stage != "prod" || account != "123" || region != "us-east-1" {
			t.Errorf("loadHealth got %+v %s %s", o, account, region)
		}
		return map[string]alias.Health{"svc-prod-a": {Enabled: true, RequireHTTPStatus: true}}, []string{"[ghost] source not found"}
	}
	run := func(args ...string) (string, error) {
		for _, k := range []string{"GITHUB_REPOSITORY", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"} {
			t.Setenv(k, ciEnv[k])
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
	sha := strings.Repeat("c", 40)
	out, err := run("--service-name", "svc", "--stage", "prod", "--service-dir", "./svc", "--function", "payments", "--to-sha", sha)
	if err != nil || loads != 1 {
		t.Fatalf("err = %v, loads = %d", err, loads)
	}
	if got.Service != "svc" || got.Stage != "prod" || got.Function != "payments" || got.ToSHA != sha || got.ToGeneration != 0 || got.Repo != "Drafteame/x" || got.Owner.RunID != "12/1" {
		t.Fatalf("input = %+v", got)
	}
	if h := got.FunctionHealth["svc-prod-a"]; !h.Enabled || !h.RequireHTTPStatus || got.SkipHealthcheck {
		t.Fatalf("input = %+v: the configured healthcheck must reach the revert", got)
	}
	if !strings.Contains(out, "Warning: healthcheck source: [ghost] source not found") {
		t.Fatalf("output %q lacks the problem reading the service", out)
	}
	if _, err := run("--service-name", "svc", "--to-generation", "4", "--skip-healthcheck"); err != nil || loads != 1 || !got.SkipHealthcheck || got.FunctionHealth != nil || got.ToGeneration != 4 {
		t.Fatalf("--skip-healthcheck read the service config (loads = %d) or ignored the flag: %+v", loads, got)
	}
}

// A code other than 0 and 1 ends the process through exit, with the error on stderr.
func TestRevertCommandExitsWithTheCodeOfTheError(t *testing.T) {
	oldRun, oldExit := revertFn, exit
	t.Cleanup(func() { revertFn, exit = oldRun, oldExit })
	revertFn = func(context.Context, recoverpkg.RevertDeps, recoverpkg.RevertInput) (recoverpkg.RevertResult, error) {
		return recoverpkg.RevertResult{}, fmt.Errorf("%w: held by run 9", recoverpkg.ErrRevertBusy)
	}
	code := -1
	exit = func(c int) { code = c }
	for _, k := range []string{"GITHUB_REPOSITORY", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"} {
		t.Setenv(k, ciEnv[k])
	}
	oldDeps := newDeps
	t.Cleanup(func() { newDeps = oldDeps })
	newDeps = func(context.Context, options) (deps, error) { return deps{}, nil }
	cmd := newCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--service-name", "svc", "--skip-healthcheck"})
	_ = cmd.ExecuteContext(t.Context())
	if code != 5 || !strings.Contains(out.String(), "held by run 9") {
		t.Fatalf("exit code = %d, output %q, want 5 with the reason", code, out.String())
	}
}

// A second revert without a target is refused with exit 1 (nothing written) and the message names what to pass.
func TestRevertCommandSecondRevertRefusalIsExitOneWithTheGenerationToPass(t *testing.T) {
	oldRun, oldExit := revertFn, exit
	t.Cleanup(func() { revertFn, exit = oldRun, oldExit })
	revertFn = func(context.Context, recoverpkg.RevertDeps, recoverpkg.RevertInput) (recoverpkg.RevertResult, error) {
		return recoverpkg.RevertResult{}, &recoverpkg.RevertRefusedError{Problems: []string{"generation 3 was reverted from generation 2 (operation op-9 went back to generation 1); pass --to-generation 1 to go to 1 explicitly"}}
	}
	called := false
	exit = func(int) { called = true }
	for _, k := range []string{"GITHUB_REPOSITORY", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"} {
		t.Setenv(k, ciEnv[k])
	}
	oldDeps := newDeps
	t.Cleanup(func() { newDeps = oldDeps })
	newDeps = func(context.Context, options) (deps, error) { return deps{}, nil }
	cmd := newCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--service-name", "svc", "--skip-healthcheck"})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || exitCodeFor(err) != 1 || called || !strings.Contains(err.Error(), "pass --to-generation 1") {
		t.Fatalf("err = %v, exit called = %t: want a plain exit-1 error naming the generation to pass", err, called)
	}
}

func TestRevertHelpSaysASecondRevertWithoutTargetIsRefused(t *testing.T) {
	help := newCmd().Long
	if !strings.Contains(help, "REFUSES") || strings.Contains(help, "goes back to the\nrelease you just reverted") {
		t.Fatal("the help must say that a revert without a target after a revert is refused")
	}
	if !strings.Contains(help, "s3:ListBucket on baselines/*") || !strings.Contains(help, "closed by an older version") {
		t.Fatal("the help must say that only old generations need s3:ListBucket")
	}
}

// runWithResultFile runs the command with revertFn answering (res, err) and returns the content of the result file
// and the exit code asked for ("" when the file was not written).
func runWithResultFile(t *testing.T, res recoverpkg.RevertResult, rerr error, stale string) (file string, code int) {
	t.Helper()
	oldRun, oldExit := revertFn, exit
	t.Cleanup(func() { revertFn, exit = oldRun, oldExit })
	revertFn = func(context.Context, recoverpkg.RevertDeps, recoverpkg.RevertInput) (recoverpkg.RevertResult, error) {
		return res, rerr
	}
	code = 0
	exit = func(c int) { code = c }
	path := filepath.Join(t.TempDir(), "result.json")
	if stale != "" {
		if err := os.WriteFile(path, []byte(stale), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(runpkg.EnvResultFile, path)
	for _, k := range []string{"GITHUB_REPOSITORY", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"} {
		t.Setenv(k, ciEnv[k])
	}
	oldDeps := newDeps
	t.Cleanup(func() { newDeps = oldDeps })
	newDeps = func(context.Context, options) (deps, error) { return deps{}, nil }
	cmd := newCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--service-name", "svc", "--skip-healthcheck"})
	_ = cmd.ExecuteContext(t.Context())
	b, err := os.ReadFile(path)
	if err != nil {
		return "", code
	}
	return string(b), code
}

func readReport(t *testing.T, file string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(file), &m); err != nil {
		t.Fatalf("result file is not JSON: %v\n%s", err, file)
	}
	if m["schemaVersion"] != float64(1) {
		t.Fatalf("schemaVersion = %v, want 1 (the schema of deploy, extended additively)", m["schemaVersion"])
	}
	return m
}

func TestRevertWritesTheResultFileOnSuccess(t *testing.T) {
	file, code := runWithResultFile(t, recoverpkg.RevertResult{
		OpID: "op-9", Status: model.OpSucceeded, FromGeneration: 5, ToGeneration: 3, ClosedGeneration: 6,
		Moved: []string{"svc-b", "svc-a"}, AlreadyThere: []string{"svc-c"}, Warnings: []string{"w"},
	}, nil, `{"result":"STALE"}`)
	m := readReport(t, file)
	if code != 0 || m["result"] != "SUCCEEDED" || m["operationId"] != "op-9" || m["closedGeneration"] != float64(6) || m["fromGeneration"] != float64(5) || m["toGeneration"] != float64(3) {
		t.Fatalf("code = %d, file = %v", code, m)
	}
	if got := fmt.Sprint(m["revertedFunctions"]); got != "[svc-a svc-b svc-c]" || fmt.Sprint(m["warnings"]) != "[w]" {
		t.Fatalf("file = %v", m)
	}
}

func TestRevertWritesTheResultFileWhenTheHealthcheckFailsAndTheRevertStands(t *testing.T) {
	file, code := runWithResultFile(t, recoverpkg.RevertResult{OpID: "op-9", Status: model.OpSucceeded, FromGeneration: 5, ToGeneration: 3, ClosedGeneration: 6, Moved: []string{"svc-a"}},
		&recoverpkg.RevertUnhealthyError{OpID: "op-9", Functions: []string{"svc-a: function error Unhandled"}}, "")
	m := readReport(t, file)
	if code != 6 || m["result"] != "SUCCEEDED" || m["closedGeneration"] != float64(6) {
		t.Fatalf("code = %d, file = %v", code, m)
	}
}

func TestRevertWritesTheResultFileForAFailedPreflight(t *testing.T) {
	file, code := runWithResultFile(t, recoverpkg.RevertResult{OpID: "op-9", FromGeneration: 5, ToGeneration: 3, Refused: []string{"function f: version 1 no longer exists in Lambda"}},
		&recoverpkg.RevertRefusedError{OpID: "op-9", Target: 3, Problems: []string{"function f: version 1 no longer exists in Lambda"}}, `{"result":"STALE"}`)
	m := readReport(t, file)
	if code != 0 && code != 1 || m["result"] != "FAILED" || m["failReason"] != "PREFLIGHT_REFUSED" || m["operationId"] != "op-9" || m["fromGeneration"] != float64(5) || m["toGeneration"] != float64(3) {
		t.Fatalf("code = %d, file = %v", code, m)
	}
	if _, has := m["closedGeneration"]; has {
		t.Fatalf("a refused revert closed no generation: %v", m)
	}
}

func TestRevertWritesTheResultFileWhenRefusedBeforeAnyOperation(t *testing.T) {
	file, _ := runWithResultFile(t, recoverpkg.RevertResult{}, &recoverpkg.RevertRefusedError{Problems: []string{"generation 3 was reverted from generation 2"}}, `{"result":"STALE"}`)
	m := readReport(t, file)
	if m["result"] != "FAILED" || m["failReason"] != "PREFLIGHT_REFUSED" || m["operationId"] != nil {
		t.Fatalf("file = %v, want FAILED with no operation (the stale file must be gone)", m)
	}
}

func TestRevertWritesTheResultFileWhenBlockedBusyOrLeaseLost(t *testing.T) {
	for name, tc := range map[string]struct {
		res    recoverpkg.RevertResult
		err    error
		result string
		code   int
	}{
		"blocked": {recoverpkg.RevertResult{OpID: "op-9"}, &recoverpkg.RevertBlockedError{OpID: "op-9", Reason: model.BlockAWSError, Step: 4, Cause: errors.New("x")}, "BLOCKED", 2},
		"busy":    {recoverpkg.RevertResult{}, fmt.Errorf("%w: held", recoverpkg.ErrRevertBusy), "BUSY", 5},
		"lease":   {recoverpkg.RevertResult{OpID: "op-9"}, fmt.Errorf("x: %w", store.ErrLeaseLost), "IN_PROGRESS", 4},
		"other":   {recoverpkg.RevertResult{}, errors.New("boom"), "FAILED", 0},
	} {
		t.Run(name, func(t *testing.T) {
			file, code := runWithResultFile(t, tc.res, tc.err, "")
			m := readReport(t, file)
			if m["result"] != tc.result || code != tc.code {
				t.Fatalf("code = %d, file = %v, want %s", code, m, tc.result)
			}
			if name == "blocked" && (m["reason"] != "AWS_ERROR" || m["failedStep"] != float64(4) || m["operationId"] != "op-9") {
				t.Fatalf("file = %v", m)
			}
		})
	}
}

func TestRevertWritesNoResultFileWithoutTheEnvironmentVariable(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	runWithResultFileEnvUnset(t)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("files written without %s: %v", runpkg.EnvResultFile, entries)
	}
}

func runWithResultFileEnvUnset(t *testing.T) {
	t.Helper()
	oldRun := revertFn
	t.Cleanup(func() { revertFn = oldRun })
	revertFn = func(context.Context, recoverpkg.RevertDeps, recoverpkg.RevertInput) (recoverpkg.RevertResult, error) {
		return recoverpkg.RevertResult{OpID: "op", Status: model.OpSucceeded}, nil
	}
	t.Setenv(runpkg.EnvResultFile, "")
	for _, k := range []string{"GITHUB_REPOSITORY", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"} {
		t.Setenv(k, ciEnv[k])
	}
	oldDeps := newDeps
	t.Cleanup(func() { newDeps = oldDeps })
	newDeps = func(context.Context, options) (deps, error) { return deps{}, nil }
	cmd := newCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--service-name", "svc", "--skip-healthcheck"})
	_ = cmd.ExecuteContext(t.Context())
}
