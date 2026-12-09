package revert

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome/outcometest"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
)

// runRevert runs the real command with revertFn answering (res, err) and returns the exit code it asked for (-1: none).
func runRevert(t *testing.T, res recoverpkg.RevertResult, rerr error) int {
	t.Helper()
	oldRun, oldExit, oldDeps := revertFn, exit, newDeps
	t.Cleanup(func() { revertFn, exit, newDeps = oldRun, oldExit, oldDeps })
	revertFn = func(context.Context, recoverpkg.RevertDeps, recoverpkg.RevertInput) (recoverpkg.RevertResult, error) {
		return res, rerr
	}
	code := -1
	exit = func(c int) { code = c }
	newDeps = func(context.Context, options) (deps, error) { return deps{Account: "123", Region: "us-east-1"}, nil }
	cmd := newCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--service-name", "svc", "--stage", "prod", "--skip-healthcheck"})
	_ = cmd.ExecuteContext(t.Context())
	return code
}

// The revert command writes reverted to the outcome file, and rolled_back.unhealthy (exit 6) when a function failed its healthcheck.
func TestRevertCommandWritesTheOutcome(t *testing.T) {
	closed := recoverpkg.RevertResult{
		OpID: "op-9", Status: model.OpSucceeded, FromGeneration: 4, ToGeneration: 2, ClosedGeneration: 5,
		Moved: []string{"svc-prod-payments"}, AlreadyThere: []string{"svc-prod-api"},
		Warnings: []string{"the IAM permissions the release added stay"},
	}
	unhealthy := closed
	unhealthy.Unhealthy = []string{"svc-prod-payments: function error Unhandled"}
	for _, tc := range []struct {
		name string
		ci   bool
		res  recoverpkg.RevertResult
		err  error
		code int
	}{
		{"reverted", true, closed, nil, -1},
		{"reverted_laptop", false, closed, nil, -1},
		{"reverted_unhealthy", true, unhealthy, &recoverpkg.RevertUnhealthyError{OpID: "op-9", Functions: unhealthy.Unhealthy}, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := outcometest.Setenv(t, tc.ci)
			if code := runRevert(t, tc.res, tc.err); code != tc.code {
				t.Fatalf("exit code = %d, want %d", code, tc.code)
			}
			outcometest.Golden(t, tc.name, outcometest.Read(t, path, nil))
		})
	}
}

// A revert that did not close writes no outcome, and a stale file of an earlier command is gone.
func TestRevertCommandRemovesTheStaleOutcome(t *testing.T) {
	path := outcometest.Setenv(t, true)
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runRevert(t, recoverpkg.RevertResult{}, fmt.Errorf("%w: held by run 9", recoverpkg.ErrRevertBusy)); code != 5 {
		t.Fatalf("exit code = %d", code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the outcome file of the earlier command is still there: %v", err)
	}
}
