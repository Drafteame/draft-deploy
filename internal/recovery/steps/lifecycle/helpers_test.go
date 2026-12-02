package lifecycle_test

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table  = "recovery-test"
	opID   = "op-1"
	fnName = "svc-dev-handler"
	secret = "s3cr3t-sentinel-value-0123456789"
)

var pk = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

func init() { telemetry.RegisterLostResponse(fakes.ErrResponseLost) }

// fakeClock never sleeps: Sleep moves time.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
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
	c.now = c.now.Add(d)
	return nil
}

// recLambda wraps the fake: it records what is asked, can report a function as
// still being created for n reads, and answers the two listings the delete step
// needs (the fake does not model them).
type recLambda struct {
	*fakes.Lambda
	mu       sync.Mutex
	deletes  []lambda.DeleteFunctionInput
	creates  []lambda.CreateFunctionInput
	pending  int               // GetFunction reads that still say Pending
	state    lambdatypes.State // when set, GetFunction reports it
	aliases  []string
	routing  map[string]float64
	mappings map[string][]string // function name or name:alias -> mapping UUIDs

	// pageSize > 0 makes the listings answer in pages with NextMarker;
	// emptyFirst makes the first page of every listing empty (the offender is on
	// the second); pageErr is returned for any page after the first.
	pageSize   int
	emptyFirst bool
	pageErr    error
	events     []string
}

func (l *recLambda) log(s string) { l.events = append(l.events, s) }

func (l *recLambda) eventList() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// paginate answers items in pages of l.pageSize with a NextMarker ("p<n>").
func paginate[T any](l *recLambda, items []T, marker *string) (out []T, next *string, err error) {
	if l.pageSize <= 0 {
		return items, nil, nil
	}
	n := 0
	if marker != nil {
		if l.pageErr != nil {
			return nil, nil, l.pageErr
		}
		n, _ = strconv.Atoi(strings.TrimPrefix(*marker, "p"))
	}
	first := n // index of the page among the pages that carry items
	if l.emptyFirst {
		if n == 0 {
			return nil, aws.String("p1"), nil
		}
		first = n - 1
	}
	lo := min(first*l.pageSize, len(items))
	hi := min(lo+l.pageSize, len(items))
	if hi < len(items) {
		next = aws.String("p" + strconv.Itoa(n+1))
	}
	return items[lo:hi], next, nil
}

func (l *recLambda) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, o ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	l.mu.Lock()
	l.creates = append(l.creates, *in)
	l.mu.Unlock()
	return l.Lambda.CreateFunction(ctx, in, o...)
}

func (l *recLambda) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	l.mu.Lock()
	l.deletes = append(l.deletes, *in)
	l.log("delete")
	l.mu.Unlock()
	return l.Lambda.DeleteFunction(ctx, in, o...)
}

func (l *recLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := l.Lambda.GetFunction(ctx, in, o...)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.log("get")
	if err == nil && l.state != "" {
		out.Configuration.State = l.state
	}
	if err == nil && l.pending > 0 {
		l.pending--
		out.Configuration.State = lambdatypes.StatePending
	}
	return out, err
}

func (l *recLambda) ListAliases(_ context.Context, in *lambda.ListAliasesInput, _ ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.log("aliases")
	names, next, err := paginate(l, l.aliases, in.Marker)
	if err != nil {
		return nil, err
	}
	out := &lambda.ListAliasesOutput{NextMarker: next}
	for _, a := range names {
		al := lambdatypes.AliasConfiguration{Name: aws.String(a), FunctionVersion: aws.String("1")}
		if w, ok := l.routing[a]; ok {
			al.RoutingConfig = &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"2": w}}
		}
		out.Aliases = append(out.Aliases, al)
	}
	return out, nil
}

func (l *recLambda) ListEventSourceMappings(_ context.Context, in *lambda.ListEventSourceMappingsInput, _ ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.log("mappings")
	ids, next, err := paginate(l, l.mappings[aws.ToString(in.FunctionName)], in.Marker)
	if err != nil {
		return nil, err
	}
	out := &lambda.ListEventSourceMappingsOutput{NextMarker: next}
	for _, id := range ids {
		out.EventSourceMappings = append(out.EventSourceMappings, lambdatypes.EventSourceMappingConfiguration{UUID: aws.String(id)})
	}
	return out, nil
}

func (l *recLambda) deleteCalls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.deletes)
}

var (
	_ awsapi.LambdaReader      = (*recLambda)(nil)
	_ awsapi.LambdaWriter      = (*recLambda)(nil)
	_ awsapi.LambdaAliasLister = (*recLambda)(nil)
	_ lifecycle.TriggerLister  = (*recLambda)(nil)
)

type env struct {
	t     *testing.T
	clock *fakeClock
	store *store.Store
	lam   *recLambda
	eng   *engine.Engine
	steps *lifecycle.Steps
}

func newEnv(t *testing.T) *env {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
	ddb := fakeddb.NewDynamoDB(table)
	ddb.Now = clock.Now
	s, err := store.New(ddb, table, store.WithClock(clock.Now))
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
	lease, err := s.Acquire(t.Context(), pk, owner, 12, opID)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, clock: clock, store: s, lam: &recLambda{
		Lambda: fakes.NewLambda(clock.Now), aliases: []string{"live"}, mappings: map[string][]string{},
	}}
	e.eng, err = engine.New(t.Context(), engine.Config{
		PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: lease, Steps: s, Clock: clock,
		Retry: engine.Policy{Rand: func() float64 { return 0 }},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.steps = &lifecycle.Steps{
		Engine: e.eng, Ledger: s, PK: pk, OpID: opID, Lambda: e.lam, Aliases: e.lam, Triggers: e.lam, Guard: lease.Guard,
		Clock: clock, PollInterval: time.Second, MaxWait: 30 * time.Second,
	}
	return e
}

// seed puts a function in the fake, as a service that already exists in AWS.
func (e *env) seed(name string) {
	e.t.Helper()
	if _, err := e.lam.Lambda.CreateFunction(e.t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(name), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123456789012:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Code: &lambdatypes.FunctionCode{ZipFile: []byte("v1")},
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) exists(name string) bool {
	e.t.Helper()
	_, err := e.lam.Lambda.GetFunction(e.t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(name)})
	return err == nil
}

// run closes a step of the given kind CONFIRMED in the ledger (a stand-in for
// the steps of the other families).
func (e *env) run(kind model.StepKind) {
	e.t.Helper()
	result := ""
	if kind == model.StepValidateService {
		result = `{"healthcheck":"passed"}`
	}
	e.runResult(kind, result)
}

func (e *env) runResult(kind model.StepKind, result string) {
	e.t.Helper()
	if _, err := e.eng.Run(e.t.Context(), engine.Spec{Kind: kind, Function: fnName, Call: func(context.Context) (string, error) { return result, nil }}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) ledger() []model.Step {
	e.t.Helper()
	s, err := e.store.ListSteps(e.t.Context(), pk, opID)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func createInput() lifecycle.CreateInput {
	return lifecycle.CreateInput{
		Name: fnName, Role: "arn:aws:iam::123456789012:role/r", Runtime: "provided.al2023", Handler: "bootstrap",
		Architecture: "arm64", MemoryMB: 256, TimeoutSec: 30,
		Layers: []string{"arn:aws:lambda:us-east-1:123456789012:layer:l:1"},
		Env:    map[string]string{"TOKEN": secret},
		Code:   lifecycle.Code{Bucket: "pkgs", Key: "svc/dev/h.zip", ObjectVersion: "v7"},
	}
}
