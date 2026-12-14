package engine_test

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table  = "recovery-test"
	opID   = "op-1"
	fnName = "svc-dev-handler"
)

var pk = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

func init() {
	// What B1's fake returns when it loses a response is the ambiguous result the
	// SPEC describes; telemetry learns it like production code does.
	telemetry.RegisterLostResponse(fakes.ErrResponseLost)
}

// fakeClock is the injected clock: Sleep records the wait and moves time, never
// blocks. The store uses the same clock, so a lease never expires by accident.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	Sleeps []time.Duration
}

func newClock() *fakeClock { return &fakeClock{now: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Sleeps = append(c.Sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

// recLease wraps the real lease and logs, in one shared order, the guard and the
// DynamoDB writes; the AWS calls of the tests log into the same slice.
type recLease struct {
	*store.Lease
	log      *eventLog
	guardErr error
}

func (l *recLease) Guard() error {
	l.log.add("guard")
	if l.guardErr != nil {
		return l.guardErr
	}
	return l.Lease.Guard()
}

func (l *recLease) TransactInfo(ctx context.Context, ws ...store.Write) (store.WriteInfo, error) {
	l.log.add("ddb")
	return l.Lease.TransactInfo(ctx, ws...)
}

type eventLog struct {
	mu sync.Mutex
	ev []string
}

func (l *eventLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ev = append(l.ev, s)
}

func (l *eventLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ev...)
}

type env struct {
	t     *testing.T
	clock *fakeClock
	ddb   *fakeddb.DynamoDB
	db    awsapi.DynamoDB
	store *store.Store
	lease *recLease
	lam   *fakes.Lambda
	log   *eventLog
}

// newEnv builds a service with a held lease, a fake Lambda with one function and
// an empty ledger. wrap lets a test put an injector in front of DynamoDB.
func newEnv(t *testing.T, wrap func(awsapi.DynamoDB) awsapi.DynamoDB) *env {
	t.Helper()
	e := &env{t: t, clock: newClock(), ddb: fakeddb.NewDynamoDB(table), log: &eventLog{}}
	e.ddb.Now = e.clock.Now
	e.db = e.ddb
	if wrap != nil {
		e.db = wrap(e.ddb)
	}
	s, err := store.New(e.db, table, store.WithClock(e.clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	e.store = s
	if err := s.Do(t.Context(), store.Create(model.State{
		Key: model.Key{PK: pk, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 12, LeaseEpoch: 3,
	})); err != nil {
		t.Fatal(err)
	}
	owner, err := store.NewOwner(4801, 1, "exec-a")
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.Acquire(t.Context(), pk, owner, 12, opID)
	if err != nil {
		t.Fatal(err)
	}
	e.lease = &recLease{Lease: l, log: e.log}
	e.lam = fakes.NewLambda(e.clock.Now)
	e.lam.SetUpdateSettleReads(0) // test steps update back to back and Verify reads the function; not about the InProgress window
	if _, err := e.lam.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(fnName), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123456789012:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Code: &lambdatypes.FunctionCode{ZipFile: []byte("v1")},
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) engine() *engine.Engine {
	e.t.Helper()
	return e.engineWith(engine.Policy{Rand: func() float64 { return 0 }})
}

func (e *env) engineWith(p engine.Policy) *engine.Engine {
	e.t.Helper()
	en, err := engine.New(e.t.Context(), engine.Config{
		PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock, Retry: p,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return en
}

// setMemory is the AWS call of a test step; it logs "aws" next to the guard.
func (e *env) setMemory(mem int32) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		e.log.add("aws")
		_, err := e.lam.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{
			FunctionName: aws.String(fnName), MemorySize: aws.Int32(mem),
		})
		return "", err
	}
}

// memoryIs is the verify of a test step: the change is there when memory matches.
func (e *env) memoryIs(mem int32) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		out, err := e.lam.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(fnName)})
		if err != nil {
			return false, "", err
		}
		return aws.ToInt32(out.Configuration.MemorySize) == mem, "", nil
	}
}

func (e *env) spec(mem int32) engine.Spec {
	return engine.Spec{
		Kind: model.StepUpdatePublishedConfig, Function: fnName,
		Desired: `{"memory":` + itoa(mem) + `}`, Call: e.setMemory(mem),
	}
}

func itoa(n int32) string { return strconv.Itoa(int(n)) }

func (e *env) memory() int32 {
	e.t.Helper()
	out, err := e.lam.GetFunction(e.t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fnName)})
	if err != nil {
		e.t.Fatal(err)
	}
	return aws.ToInt32(out.Configuration.MemorySize)
}

func (e *env) step(n int64) model.Step {
	e.t.Helper()
	s, err := e.store.GetStep(e.t.Context(), pk, opID, n)
	if err != nil {
		e.t.Fatalf("step %d: %v", n, err)
	}
	return s
}

func (e *env) steps() []model.Step {
	e.t.Helper()
	s, err := e.store.ListSteps(e.t.Context(), pk, opID)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}
