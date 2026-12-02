package recover

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const exitTable = "state"

var exitPK = model.PartitionKey("111111111111", "us-east-2", "orders", "dev")

type exitFactory struct{ db awsapi.DynamoDB }

func (f exitFactory) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) { return f.db, nil }
func (exitFactory) NewS3(context.Context) (awsapi.S3, error)               { return nil, nil }

// failCFN answers every DescribeStacks with err.
type failCFN struct {
	awsapi.CloudFormation
	err error
}

func (f failCFN) DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	return nil, f.err
}

type exitFix struct {
	ddb *fakeddb.DynamoDB
	st  *store.Store
	cfn *fakes.CloudFormation
	env CommandEnv
	out *bytes.Buffer
}

// exitFixture: orders/dev registered at generation 3, AVAILABLE, with a Serverless stack in UPDATE_COMPLETE.
func exitFixture(t *testing.T) *exitFix {
	t.Helper()
	ddb := fakeddb.NewDynamoDB(exitTable)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	st, err := store.New(ddb, exitTable, store.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Do(t.Context(), store.Create(model.State{Key: model.Key{PK: exitPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 3, LeaseEpoch: 2})); err != nil {
		t.Fatal(err)
	}
	f := &exitFix{ddb: ddb, st: st, cfn: fakes.NewCloudFormation(), out: &bytes.Buffer{}}
	f.cfn.AddStack("orders-dev", cfntypes.StackStatusUpdateComplete)
	f.env = CommandEnv{
		Config: recovery.Config{StateTable: exitTable, PackageBucket: "b"}, Factory: exitFactory{db: ddb}, CFN: f.cfn,
		Identity: func(context.Context) (string, string, error) { return "111111111111", "us-east-2", nil },
		Now:      func() time.Time { return now }, NewID: func() string { return "id1" }, Out: f.out,
	}
	return f
}

var exitOpts = ExitOptions{Service: "orders", Stage: "dev"}

func (f *exitFix) requireNotExited(t *testing.T) {
	t.Helper()
	s, err := f.st.GetState(t.Context(), exitPK)
	if err != nil || s.Exited || s.Generation != 3 {
		t.Fatalf("state = %+v, err %v, want untouched", s, err)
	}
	if _, err := f.st.GetOp(t.Context(), exitPK, "op-exit-id1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an EXIT op was written: %v", err)
	}
}

func TestExitWritesTheOperationAndTheMarkers(t *testing.T) {
	f := exitFixture(t)
	if err := RunExit(t.Context(), f.env, exitOpts); err != nil {
		t.Fatalf("RunExit: %v", err)
	}
	s, err := f.st.GetStateRaw(t.Context(), exitPK)
	if err != nil || !s.Exited || s.ExitedGeneration != 3 || s.Generation != 3 || !strings.Contains(s.ExitedStackID, "stack/orders-dev/") {
		t.Fatalf("state = %+v, err %v", s, err)
	}
	op, err := f.st.GetOp(t.Context(), exitPK, "op-exit-id1")
	if err != nil || op.Kind != model.OpKindExit || op.Status != model.OpSucceeded || op.BaseGeneration != 3 {
		t.Fatalf("op = %+v, err %v", op, err)
	}
	if !strings.Contains(f.out.String(), "left draft-deploy at generation 3") {
		t.Fatalf("output: %s", f.out)
	}
	if err := RunExit(t.Context(), f.env, exitOpts); !errors.Is(err, ErrExitRefused) {
		t.Fatalf("a second exit: %v, want it refused", err)
	}
}

func TestExitIsRefusedWithoutAWrite(t *testing.T) {
	cases := map[string]func(f *exitFix){
		"an operation is open": func(f *exitFix) {
			w := store.UpdateState(exitPK, store.Fence{Epoch: 2}, []store.Change{store.Set("availability", model.AvailabilityBusy), store.Set("activeOperationId", "op-1"), store.Set("leaseOwner", "x"), store.Set("leaseEpoch", int64(3))})
			if err := f.st.Do(t.Context(), w); err != nil {
				t.Fatal(err)
			}
		},
		"no stack":             func(f *exitFix) { f.cfn.RemoveStack("orders-dev") },
		"stack IN_PROGRESS":    func(f *exitFix) { f.cfn.AddStack("orders-dev", cfntypes.StackStatusUpdateInProgress) },
		"stack in rollback":    func(f *exitFix) { f.cfn.AddStack("orders-dev", cfntypes.StackStatusUpdateRollbackComplete) },
		"stack cannot be read": func(f *exitFix) { f.env.CFN = failCFN{err: errors.New("AccessDenied")} },
		"service not onboarded": func(f *exitFix) {
			f.env.Identity = func(context.Context) (string, string, error) { return "999999999999", "us-east-2", nil }
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := exitFixture(t)
			setup(f)
			if err := RunExit(t.Context(), f.env, exitOpts); !errors.Is(err, ErrExitRefused) {
				t.Fatalf("err = %v, want ErrExitRefused", err)
			}
			if name != "service not onboarded" && name != "an operation is open" {
				f.requireNotExited(t)
			}
			if f.out.Len() != 0 {
				t.Fatalf("output on a refusal: %s", f.out)
			}
		})
	}
}

// The three stable states are accepted.
func TestExitAcceptsTheStableStates(t *testing.T) {
	for _, status := range []cfntypes.StackStatus{cfntypes.StackStatusCreateComplete, cfntypes.StackStatusUpdateComplete, cfntypes.StackStatusImportComplete} {
		f := exitFixture(t)
		f.cfn.AddStack("orders-dev", status)
		if err := RunExit(t.Context(), f.env, exitOpts); err != nil {
			t.Fatalf("%s: %v", status, err)
		}
	}
}

// Every command that reads STATE refuses an exited service with the same message.
func TestEveryCommandRefusesAnExitedService(t *testing.T) {
	f := exitFixture(t)
	if err := RunExit(t.Context(), f.env, exitOpts); err != nil {
		t.Fatal(err)
	}
	owner := store.Owner{Name: "o1", RunID: "1/1"}
	check := func(name string, err error) {
		t.Helper()
		var se *store.ServiceExitedError
		if !errors.Is(err, store.ErrServiceExited) || !errors.As(err, &se) || !strings.Contains(err.Error(), "left draft-deploy on 2026-12-02") {
			t.Errorf("%s: err = %v, want the exited refusal", name, err)
		}
	}
	_, err := Reauthorize(t.Context(), f.st, ReauthorizeInput{PK: exitPK, OpID: "op-1", Actor: "a", Reason: "r"})
	check("reauthorize", err)
	_, err = Takeover(t.Context(), f.st, fakes.NewGitHub(), TakeoverInput{PK: exitPK, Repo: "o/r", Owner: owner})
	check("takeover", err)
	_, err = TakeoverOnboarding(t.Context(), f.st, fakes.NewGitHub(), TakeoverInput{PK: exitPK, Repo: "o/r", Owner: owner})
	check("takeover onboarding", err)
	_, err = NewCanceller(f.st, NewStoreCancelLease(f.st)).Cancel(t.Context(), CancelRequest{Account: "111111111111", Region: "us-east-2", Service: "orders", Stage: "dev", Owner: "c1", RunID: "local", Reason: "x"})
	check("cancel", err)
	now := func() time.Time { return time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC) }
	_, err = Rollback(t.Context(), RollbackDeps{Store: f.st, GitHub: fakes.NewGitHub(), Baseline: baseline.NewS3(fakes.NewS3(now), "b"), Clients: RollbackClients{Lambda: fakes.NewLambda(now)}}, RollbackInput{Service: "orders", Stage: "dev", Account: "111111111111", Region: "us-east-2", Repo: "o/r", Owner: owner})
	check("rollback", err)
	_, _, err = adoptTarget(t.Context(), f.st, AdoptInput{PK: exitPK, Service: "orders", Stage: "dev", OpID: "op-1", Actor: "a", Reason: "r"})
	check("adopt", err)
}

// status shows EXITED and keeps working.
func TestStatusShowsExited(t *testing.T) {
	f := exitFixture(t)
	if err := RunExit(t.Context(), f.env, exitOpts); err != nil {
		t.Fatal(err)
	}
	got, err := NewStatusReader(f.st, nil, exitTable, nil).Service(t.Context(), StatusRequest{Account: "111111111111", Region: "us-east-2", Service: "orders", Stage: "dev"})
	if err != nil || got.Availability != model.AvailabilityExited || !got.Registered || got.Generation != 3 {
		t.Fatalf("status = %+v, err %v", got, err)
	}
}
