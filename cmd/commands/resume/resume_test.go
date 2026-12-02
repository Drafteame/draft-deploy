package resume

import (
	"bytes"
	"context"
	"strings"
	"testing"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
)

// Without the opt-in Exec would run the classic deploy: resume refuses before it, and builds nothing.
func TestResumeWithoutTheOptInNeverReachesExec(t *testing.T) {
	old, oldExec, oldEnv := recovery.Flags, execWith, getenv
	t.Cleanup(func() { recovery.Flags, execWith, getenv = old, oldExec, oldEnv })
	recovery.Flags = recovery.Config{}
	getenv = func(string) string { return "" }
	called := false
	execWith = func(context.Context, deployaction.Options, deployaction.Deps) error { called = true; return nil }
	var out bytes.Buffer
	err := execute(t.Context(), &out)
	if err == nil || !strings.Contains(err.Error(), "--state-table and --package-bucket") || called {
		t.Fatalf("err = %v, exec called = %v", err, called)
	}
}

// With the opt-in the hooks are the ones of resume: a package hook that never compiles and run.Resume instead of run.Deploy.
func TestResumeWiresItsOwnHooks(t *testing.T) {
	old, oldExec, oldEnv, oldFn := recovery.Flags, execWith, getenv, resumeFn
	t.Cleanup(func() { recovery.Flags, execWith, getenv, resumeFn = old, oldExec, oldEnv, oldFn })
	recovery.Flags = recovery.Config{StateTable: "t", PackageBucket: "b"}
	getenv = func(k string) string {
		return map[string]string{"GITHUB_REPOSITORY": "o/r", "GITHUB_TOKEN": "tok", "GITHUB_SHA": "abc123"}[k]
	}
	resumed := false
	resumeFn = func(_ context.Context, _ run.Deps, in run.ResumeInput) (run.Report, error) {
		// The commit this process runs from is GITHUB_SHA: it is what resume compares with the commit of the operation.
		resumed = in.Repo == "o/r" && in.GitHub != nil && in.CheckoutSHA == "abc123"
		return run.Report{Result: "SUCCEEDED", OperationID: "op-1", ClosedGeneration: 2}, nil
	}
	execWith = func(ctx context.Context, _ deployaction.Options, d deployaction.Deps) error {
		h := d.Recovery
		if h == nil || h.Package == nil || h.Deploy == nil {
			t.Fatalf("hooks = %+v", h)
		}
		// The split alias a canary or gradual rollout leaves is judged by the ledger, not refused by the preflight.
		if !h.DeferSplitAlias {
			t.Fatal("resume must defer the split alias preflight to the ledger (run.CheckSplitAliases)")
		}
		hash, err := h.Package(ctx, deployaction.Options{}, deployaction.PackageRequest{})
		if err != nil || hash != "" {
			t.Fatalf("package hook = %q, %v", hash, err)
		}
		_, err = h.Deploy(ctx, run.Deps{}, run.Input{Service: "svc", Stage: "dev"})
		return err
	}
	var out bytes.Buffer
	if err := execute(t.Context(), &out); err != nil || !resumed {
		t.Fatalf("err = %v, resumed = %v", err, resumed)
	}
	if got := out.String(); !strings.Contains(got, "resume svc/dev: SUCCEEDED (operation op-1, generation 2)") || strings.Contains(got, "tok") {
		t.Fatalf("output = %q", got)
	}
}
