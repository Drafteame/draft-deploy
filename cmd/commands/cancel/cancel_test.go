package cancel

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const table = "state"

type factory struct{ db awsapi.DynamoDB }

func (f factory) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) { return f.db, nil }
func (factory) NewS3(context.Context) (awsapi.S3, error)               { return nil, nil }

// lease is a reservation that always succeeds, standing in for S2.
type lease struct{ epoch int64 }

func (l lease) Acquire(context.Context, string, string, string) (store.Fence, error) {
	return store.Fence{Owner: "cancel", Epoch: l.epoch}, nil
}
func (lease) Release(context.Context, string, store.Fence) error { return nil }

func run(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newCmd()
	var out, errb bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errb)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	return out.String(), errb.String(), err
}

// withFakes seeds an open op without steps whose lease is held by "cancel"
// at epoch 1 (the fence the fake lease hands out) and returns the store.
func withFakes(t *testing.T) *store.Store {
	t.Helper()
	ddb := fault.NewDynamoDB(table)
	st, err := store.New(ddb, table)
	if err != nil {
		t.Fatal(err)
	}
	pk := model.PartitionKey("111111111111", "us-east-1", "orders", "prod")
	state := model.State{
		Key: model.Key{PK: pk, SK: model.SKState}, Availability: model.AvailabilityBusy, Generation: 3,
		ActiveOperationID: "op1", LeaseOwner: "cancel", LeaseEpoch: 1, LeaseExpiresAt: 1,
	}
	op := model.Op{Key: model.Key{PK: pk, SK: model.OpSK("op1")}, Kind: model.OpKindDeploy, Status: model.OpRunning, Direction: model.DirectionForward, Revision: 1}
	for _, w := range []store.Write{store.Create(state), store.Create(op)} {
		if err := st.Do(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	oldEnv, oldLease := newEnv, newLease
	t.Cleanup(func() { newEnv, newLease = oldEnv, oldLease })
	newLease = func(*store.Store) recoverpkg.CancelLease { return lease{epoch: 1} }
	newEnv = func(cmd *cobra.Command, _ string) (recoverpkg.CommandEnv, error) {
		return recoverpkg.CommandEnv{
			Config:   recovery.Config{StateTable: table, PackageBucket: "b"},
			Factory:  factory{db: ddb},
			Identity: func(context.Context) (string, string, error) { return "111111111111", "us-east-1", nil },
			Lease:    newLease, Out: cmd.OutOrStdout(),
		}, nil
	}
	return st
}

func TestCancelCommandCancels(t *testing.T) {
	st := withFakes(t)
	out, _, err := run(t, "--service-name", "orders", "--stage", "prod", "--reason", "wrong package")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Cancelled operation op1 of orders/prod") || !strings.Contains(out, "wrong package") {
		t.Fatalf("stdout %q", out)
	}
	pk := model.PartitionKey("111111111111", "us-east-1", "orders", "prod")
	op, err := st.GetOp(t.Context(), pk, "op1")
	if err != nil || op.Status != model.OpCancelled {
		t.Fatalf("op=%+v err=%v", op, err)
	}
}

func TestCancelCommandRequiresReason(t *testing.T) {
	st := withFakes(t)
	_, errOut, err := run(t, "--service-name", "orders", "--stage", "prod")
	if err == nil || !strings.Contains(err.Error(), "--reason is required") {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(errOut, "reason") {
		t.Fatalf("stderr %q", errOut)
	}
	pk := model.PartitionKey("111111111111", "us-east-1", "orders", "prod")
	if op, _ := st.GetOp(t.Context(), pk, "op1"); op.Status != model.OpRunning {
		t.Fatalf("op changed: %+v", op)
	}
}

func TestCancelCommandNeedsServiceName(t *testing.T) {
	withFakes(t)
	if _, _, err := run(t, "--reason", "x"); err == nil {
		t.Fatal("--service-name is required")
	}
}

// TestCancelCommandDisabledMode uses the real environment of the command: with
// no table and no bucket it stops before any AWS client exists.
func TestCancelCommandDisabledMode(t *testing.T) {
	t.Setenv(recovery.EnvStateTable, "")
	t.Setenv(recovery.EnvPackageBucket, "")
	old := recovery.Flags
	recovery.Flags = recovery.Config{}
	t.Cleanup(func() { recovery.Flags = old })

	out, _, err := run(t, "--service-name", "orders", "--stage", "prod", "--reason", "x")
	if err == nil || !strings.Contains(err.Error(), "recoverable mode is not active") || out != "" {
		t.Fatalf("err=%v out=%q", err, out)
	}
}

func TestCancelCommandWithoutReservationWiringRefuses(t *testing.T) {
	withFakes(t)
	oldLease := newLease
	t.Cleanup(func() { newLease = oldLease })
	newEnv = func(cmd *cobra.Command, _ string) (recoverpkg.CommandEnv, error) {
		return recoverpkg.CommandEnv{
			Config:  recovery.Config{StateTable: table, PackageBucket: "b"},
			Factory: factory{db: fault.NewDynamoDB(table)}, Out: cmd.OutOrStdout(),
		}, nil
	}
	if _, _, err := run(t, "--service-name", "orders", "--reason", "x"); err == nil {
		t.Fatal("cancel without a reservation must refuse")
	}
}

// TestCancelCommandIsWired: the default newLease is not nil, newEnv hands it to
// the command, and cancel runs end to end over it (no stub): a BUSY service whose
// lease expired is cancelled and freed.
func TestCancelCommandIsWired(t *testing.T) {
	if newLease == nil {
		t.Fatal("newLease is not wired")
	}
	if recovery.Flags.StateTable == "" {
		old := recovery.Flags
		recovery.Flags = recovery.Config{StateTable: table, PackageBucket: "b"}
		t.Cleanup(func() { recovery.Flags = old })
	}
	env, err := newEnv(newCmd(), "")
	if err != nil {
		t.Fatal(err)
	}
	if env.Lease == nil {
		t.Fatal("the environment of the command has no reservation")
	}

	realLease := newLease
	st := withFakes(t)
	newLease = realLease // withFakes installed a stub; use the real one
	out, _, err := run(t, "--service-name", "orders", "--stage", "prod", "--reason", "wrong package")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Cancelled operation op1 of orders/prod") {
		t.Fatalf("stdout %q", out)
	}
	pk := model.PartitionKey("111111111111", "us-east-1", "orders", "prod")
	state, _ := st.GetState(t.Context(), pk)
	if state.Availability != model.AvailabilityAvailable || state.ActiveOperationID != "" || state.LeaseOwner != "" {
		t.Fatalf("state %+v", state)
	}
	if op, _ := st.GetOp(t.Context(), pk, "op1"); op.Status != model.OpCancelled {
		t.Fatalf("op %+v", op)
	}
}

func TestCancelCommandWritesHashedActorAndReason(t *testing.T) {
	st := withFakes(t)
	t.Setenv("GITHUB_TRIGGERING_ACTOR", "")
	t.Setenv("GITHUB_ACTOR", "octocat")
	if _, _, err := run(t, "--service-name", "orders", "--stage", "prod", "--reason", "wrong package"); err != nil {
		t.Fatal(err)
	}
	pk := model.PartitionKey("111111111111", "us-east-1", "orders", "prod")
	op, _ := st.GetOp(t.Context(), pk, "op1")
	if op.CancelReason != "wrong package" || !strings.HasPrefix(op.CancelActor, "sha256:") || strings.Contains(op.CancelActor, "octocat") {
		t.Fatalf("op %+v", op)
	}
}

func TestCancelCommandRejectsMultiLineReasonBeforeAnything(t *testing.T) {
	st := withFakes(t)
	if _, _, err := run(t, "--service-name", "orders", "--stage", "prod", "--reason", "a\nb"); err == nil || !strings.Contains(err.Error(), "single line") {
		t.Fatalf("err=%v", err)
	}
	pk := model.PartitionKey("111111111111", "us-east-1", "orders", "prod")
	if op, _ := st.GetOp(t.Context(), pk, "op1"); op.Status != model.OpRunning || op.CancelReason != "" {
		t.Fatalf("op %+v", op)
	}
}
