package takeover

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table = "recovery-test"
	repo  = "Drafteame/platform-test"
	opID  = "op-X"
)

var pk = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

// seed leaves svc/dev BLOCKED by run 4821/1, whose lease already expired.
func seed(t *testing.T, run awsapi.RunStatus) (*store.Store, *fakes.GitHub) {
	t.Helper()
	now := time.UnixMilli(1_700_000_000_000)
	db := fault.NewDynamoDB(table)
	st, err := store.New(db, table, store.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := st.Do(ctx, store.Create(model.State{Key: model.Key{PK: pk, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 1})); err != nil {
		t.Fatal(err)
	}
	old, err := store.NewOwner(4821, 1, "exec-1")
	if err != nil {
		t.Fatal(err)
	}
	l, err := st.Acquire(ctx, pk, old, 1, opID)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Transact(ctx, store.Create(model.Op{Key: model.Key{PK: pk, SK: model.OpSK(opID)}, Kind: model.OpKindDeploy,
		Status: model.OpRunning, Direction: model.DirectionForward, Revision: 1, BaseGeneration: 1})); err != nil {
		t.Fatal(err)
	}
	// The lease was taken at `now` and lasts 5 minutes: the store of the command
	// reads it 10 minutes later.
	later, err := store.New(db, table, store.WithClock(func() time.Time { return now.Add(10 * time.Minute) }))
	if err != nil {
		t.Fatal(err)
	}
	gh := fakes.NewGitHub()
	gh.SetRun(repo, 4821, 1, run)
	return later, gh
}

func execute(t *testing.T, st *store.Store, gh awsapi.GitHub, args ...string) (string, error) {
	t.Helper()
	old, oldWait, oldExit := newDeps, wait, exit
	t.Cleanup(func() { newDeps, wait, exit = old, oldWait, oldExit })
	exitCode = 0
	exit = func(c int) { exitCode = c }
	wait.poll, wait.max = time.Millisecond, 3*time.Millisecond
	newDeps = func(context.Context, options) (deps, error) { return deps{Store: st, GitHub: gh, PK: pk}, nil }
	cmd := newCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

var exitCode int

var base = []string{"--service-name", "svc", "--stage", "dev", "--repo", repo, "--run-id", "4822", "--run-attempt", "1"}

func TestTakeoverCommandTakesOverAfterGitHubConfirms(t *testing.T) {
	st, gh := seed(t, awsapi.RunCompleted)
	out, err := execute(t, st, gh, base...)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "run 4821/1 ended") || !strings.Contains(out, "turn 2") {
		t.Fatalf("output = %q", out)
	}
	s, _ := st.GetState(t.Context(), pk)
	if s.LeaseRunID != "4822/1" || s.LeaseEpoch != 2 {
		t.Fatalf("STATE = %+v", s)
	}
}

func TestTakeoverCommandDoesNotTakeOverWhileTheRunIsRunning(t *testing.T) {
	st, gh := seed(t, awsapi.RunInProgress)
	gh.SetCancelCompletes(false)
	_, err := execute(t, st, gh, base...)
	if err == nil || exitCode != ExitNotConfirmed {
		t.Fatalf("err = %v, exit = %d, want exit %d", err, exitCode, ExitNotConfirmed)
	}
	if s, _ := st.GetState(t.Context(), pk); s.LeaseEpoch != 1 {
		t.Fatalf("STATE = %+v", s)
	}
}

func TestTakeoverCommandDoesNotTakeOverWhenGitHubDoesNotAnswer(t *testing.T) {
	st, gh := seed(t, awsapi.RunCompleted)
	gh.SetError(errors.New("down"))
	if _, err := execute(t, st, gh, base...); err == nil || exitCode != ExitNotConfirmed {
		t.Fatalf("err = %v, exit = %d", err, exitCode)
	}
	if s, _ := st.GetState(t.Context(), pk); s.LeaseEpoch != 1 {
		t.Fatalf("STATE = %+v", s)
	}
}

func TestTakeoverCommandNeedsToKnowWhoItIs(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "")
	t.Setenv("GITHUB_RUN_ID", "")
	t.Setenv("GITHUB_RUN_ATTEMPT", "")
	st, gh := seed(t, awsapi.RunCompleted)
	if _, err := execute(t, st, gh, "--service-name", "svc"); err == nil || !strings.Contains(err.Error(), "--run-id") {
		t.Fatalf("err = %v", err)
	}
	if _, err := execute(t, st, gh); err == nil {
		t.Fatal("--service-name is required")
	}
	if exitCode != 0 {
		t.Fatalf("a usage error must not use the busy exit code: %d", exitCode)
	}
}

func TestTakeoverCommandDoesNotNeedThePackageBucket(t *testing.T) {
	t.Setenv("DRAFT_DEPLOY_STATE_TABLE", "")
	t.Setenv("DRAFT_DEPLOY_PACKAGE_BUCKET", "")
	_, err := newDeps(t.Context(), options{Service: "svc", Stage: "dev"})
	if err == nil || !strings.Contains(err.Error(), "--state-table") || strings.Contains(err.Error(), "package-bucket") {
		t.Fatalf("err = %v", err)
	}
}
