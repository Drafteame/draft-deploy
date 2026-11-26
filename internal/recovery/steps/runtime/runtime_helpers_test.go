package runtime_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table     = "recovery-test"
	opID      = "op-1"
	fnName    = "svc-dev-handler"
	aliasName = "live"
	// secret is a sentinel that must never reach a span.
	secret = "s3cr3t-sentinel-value-x4"
)

var pk = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

func init() { telemetry.RegisterLostResponse(fakes.ErrResponseLost) }

// fakeClock never blocks: Sleep records the wait and moves time.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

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
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

func (c *fakeClock) slept() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sleeps)
}

type env struct {
	t     *testing.T
	clock *fakeClock
	store *store.Store
	lease *store.Lease
	lam   *fakes.Lambda
	steps *runtime.Steps
}

// newEnv builds a service with a held lease, a fake Lambda with one function
// published and aliased as "live", and the step constructors under test.
func newEnv(t *testing.T) *env {
	t.Helper()
	clk := &fakeClock{now: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
	ddb := fakeddb.NewDynamoDB(table)
	ddb.Now = clk.Now
	s, err := store.New(ddb, table, store.WithClock(clk.Now))
	if err != nil {
		t.Fatal(err)
	}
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
	lam := fakes.NewLambda(clk.Now)
	ctx := t.Context()
	if _, err := lam.CreateFunction(ctx, &lambda.CreateFunctionInput{
		FunctionName: aws.String(fnName), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123456789012:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Code: &lambdatypes.FunctionCode{ZipFile: []byte("v1")},
	}); err != nil {
		t.Fatal(err)
	}
	pub, err := lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(fnName)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lam.CreateAlias(ctx, &lambda.CreateAliasInput{
		FunctionName: aws.String(fnName), Name: aws.String(aliasName), FunctionVersion: pub.Version,
	}); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, clock: clk, store: s, lease: l, lam: lam, steps: &runtime.Steps{
		Lambda: lam, Clock: clk, PollInterval: 5 * time.Second, PollTimeout: time.Minute,
	}}
}

func (e *env) engine() *engine.Engine {
	e.t.Helper()
	en, err := engine.New(e.t.Context(), engine.Config{
		PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock,
		Retry: engine.Policy{Rand: func() float64 { return 0 }},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return en
}

func (e *env) step(n int64) model.Step {
	e.t.Helper()
	s, err := e.store.GetStep(e.t.Context(), pk, opID, n)
	if err != nil {
		e.t.Fatalf("step %d: %v", n, err)
	}
	return s
}

func (e *env) reserved() *int32 {
	e.t.Helper()
	out, err := e.lam.GetFunctionConcurrency(e.t.Context(), &lambda.GetFunctionConcurrencyInput{FunctionName: aws.String(fnName)})
	if err != nil {
		e.t.Fatal(err)
	}
	return out.ReservedConcurrentExecutions
}

func (e *env) tags() map[string]string {
	e.t.Helper()
	out, err := e.lam.ListTags(e.t.Context(), &lambda.ListTagsInput{Resource: aws.String(fakes.FunctionARN(fnName))})
	if err != nil {
		e.t.Fatal(err)
	}
	return out.Tags
}

func i32(n int32) *int32 { return &n }

// must unwraps a constructor result: a constructor refusing valid input is a
// bug of the test, reported by panic (the test fails with the message).
func must(s engine.Spec, err error) engine.Spec {
	if err != nil {
		panic(err)
	}
	return s
}
