package rollback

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

// runRollback runs the real command with rollbackFn answering (res, err) and returns the exit code it asked for (-1: none).
func runRollback(t *testing.T, res recoverpkg.RollbackResult, rerr error) int {
	t.Helper()
	oldRun, oldExit, oldDeps := rollbackFn, exit, newDeps
	t.Cleanup(func() { rollbackFn, exit, newDeps = oldRun, oldExit, oldDeps })
	rollbackFn = func(context.Context, recoverpkg.RollbackDeps, recoverpkg.RollbackInput) (recoverpkg.RollbackResult, error) {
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

// The rollback command writes rolled_back.by_command to the outcome file, and rolled_back.unhealthy (exit 6) when a restored function
// failed its healthcheck.
func TestRollbackCommandWritesTheOutcome(t *testing.T) {
	closed := recoverpkg.RollbackResult{
		OpID: "op-9", Status: model.OpRolledBack, ClosedGeneration: 4,
		Restored: []string{"svc-prod-payments", "svc-prod-api"}, Deleted: []string{"svc-prod-new"},
		Warnings: []string{"the IAM permissions the deploy added stay"},
	}
	unhealthy := closed
	unhealthy.Unhealthy = []string{"svc-prod-payments: function error Unhandled"}
	for _, tc := range []struct {
		name string
		ci   bool
		res  recoverpkg.RollbackResult
		err  error
		code int
	}{
		{"rolled_back_by_command", true, closed, nil, -1},
		{"rolled_back_by_command_laptop", false, closed, nil, -1},
		{"rolled_back_unhealthy", true, unhealthy, &recoverpkg.UnhealthyError{OpID: "op-9", Functions: unhealthy.Unhealthy}, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := outcometest.Setenv(t, tc.ci)
			if code := runRollback(t, tc.res, tc.err); code != tc.code {
				t.Fatalf("exit code = %d, want %d", code, tc.code)
			}
			outcometest.Golden(t, tc.name, outcometest.Read(t, path, nil))
		})
	}
}

// A rollback that blocked again writes no outcome, and a stale file of an earlier command is gone.
func TestRollbackCommandRemovesTheStaleOutcome(t *testing.T) {
	path := outcometest.Setenv(t, true)
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := &recoverpkg.RollbackBlockedError{Reason: model.BlockDrift, Cause: fmt.Errorf("boom")}
	if code := runRollback(t, recoverpkg.RollbackResult{OpID: "op-9", BlockReason: model.BlockDrift}, blocked); code != 2 {
		t.Fatalf("exit code = %d", code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the outcome file of the earlier command is still there: %v", err)
	}
}
