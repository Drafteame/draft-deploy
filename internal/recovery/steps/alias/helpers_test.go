package alias_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table  = "recovery-test"
	opID   = "op-1"
	fnName = "svc-dev-handler"
	live   = "live"
	secret = "s3cr3t-sentinel-value"
)

var pk = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

func init() { telemetry.RegisterLostResponse(fakes.ErrResponseLost) }

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	Sleeps []time.Duration
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Sleeps are recorded, time does not move: a real run renews the lease while it
	// waits (G1); these tests have no renewer and must not let the lease expire.
	c.Sleeps = append(c.Sleeps, d)
	return nil
}

// fakeCW answers GetMetricStatistics per ExecutedVersion dimension.
type fakeCW struct {
	mu    sync.Mutex
	data  map[string]map[string]float64 // version -> metric -> sum
	fail  error
	calls int
}

func (f *fakeCW) set(version string, errors, invocations float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data == nil {
		f.data = map[string]map[string]float64{}
	}
	f.data[version] = map[string]float64{"Errors": errors, "Invocations": invocations}
}

func (f *fakeCW) GetMetricStatistics(_ context.Context, in *cloudwatch.GetMetricStatisticsInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail != nil {
		return nil, f.fail
	}
	var version string
	for _, d := range in.Dimensions {
		if aws.ToString(d.Name) == "ExecutedVersion" {
			version = aws.ToString(d.Value)
		}
	}
	m, ok := f.data[version]
	if !ok {
		return &cloudwatch.GetMetricStatisticsOutput{}, nil // no datapoints
	}
	sum := m[aws.ToString(in.MetricName)]
	return &cloudwatch.GetMetricStatisticsOutput{Datapoints: []cwtypes.Datapoint{{Sum: aws.Float64(sum)}}}, nil
}

type env struct {
	t     *testing.T
	clock *fakeClock
	store *store.Store
	lease *store.Lease
	lam   *fakes.Lambda
	cw    *fakeCW
	eng   *engine.Engine
	ctl   *alias.Controller
	blue  string // version 1
	green string // version 2
	n     int
}

// newEnv builds a service whose function has two published versions: blue (1)
// and green (2). The alias "live" points to blue unless noAlias.
func newEnv(t *testing.T, noAlias bool) *env {
	t.Helper()
	e := &env{t: t, clock: &fakeClock{now: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}, cw: &fakeCW{}}
	ddb := fakeddb.NewDynamoDB(table)
	ddb.Now = e.clock.Now
	s, err := store.New(ddb, table, store.WithClock(e.clock.Now))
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
	if e.lease, err = s.Acquire(t.Context(), pk, owner, 12, opID); err != nil {
		t.Fatal(err)
	}
	e.lam = fakes.NewLambda(e.clock.Now)
	e.lam.SetUpdateSettleReads(0) // the fixture seeds with update + publish; these tests do not exercise the InProgress window
	if _, err := e.lam.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(fnName), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123456789012:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Code: &lambdatypes.FunctionCode{ZipFile: []byte("v1")},
	}); err != nil {
		t.Fatal(err)
	}
	e.blue = e.publish()
	e.green = e.publish()
	if !noAlias {
		if _, err := e.lam.CreateAlias(t.Context(), &lambda.CreateAliasInput{
			FunctionName: aws.String(fnName), Name: aws.String(live), FunctionVersion: aws.String(e.blue),
		}); err != nil {
			t.Fatal(err)
		}
	}
	e.eng, err = engine.New(t.Context(), engine.Config{
		PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock,
		Retry: engine.Policy{Rand: func() float64 { return 0 }},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.ctl = e.controller(nil)
	return e
}

func (e *env) controller(inv awsapi.LambdaInvoker) *alias.Controller {
	return e.controllerWith(e.lam, inv)
}

func (e *env) controllerWith(lam awsapi.Lambda, inv awsapi.LambdaInvoker) *alias.Controller {
	e.t.Helper()
	if inv == nil {
		inv = e.lam
	}
	c, err := alias.New(alias.Config{
		Engine: e.eng, Steps: e.store, PK: pk, OpID: opID, Lambda: lam, Invoker: inv, Metrics: e.cw, Clock: e.clock,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// publish changes the code and publishes: Lambda publishes no new version for
// identical code.
func (e *env) publish() string {
	e.t.Helper()
	e.n++
	if _, err := e.lam.UpdateFunctionCode(e.t.Context(), &lambda.UpdateFunctionCodeInput{
		FunctionName: aws.String(fnName), ZipFile: []byte("code-" + strconv.Itoa(e.n)),
	}); err != nil {
		e.t.Fatal(err)
	}
	out, err := e.lam.PublishVersion(e.t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(fnName)})
	if err != nil {
		e.t.Fatal(err)
	}
	return aws.ToString(out.Version)
}

func (e *env) params(health bool) alias.Params {
	p := alias.Params{Function: fnName, Alias: live, Version: e.green}
	if health {
		p.Health = alias.Health{Enabled: true}
	}
	return p
}

// handler makes `version` answer the healthcheck with a Lambda function error
// whose body carries the secret sentinel, or OK.
func (e *env) failing(version string) {
	e.lam.SetInvokeHandler(fnName, version, func(string, []byte) (fakes.InvokeResult, error) {
		body, _ := json.Marshal(map[string]string{"errorType": "Boom", "errorMessage": secret})
		return fakes.InvokeResult{FunctionError: "Unhandled", Payload: body}, nil
	})
}

// returnsStatus makes every invocation (any version) answer an HTTP response with the status.
func (e *env) returnsStatus(code int) {
	h := func(string, []byte) (fakes.InvokeResult, error) {
		return fakes.InvokeResult{Payload: []byte(fmt.Sprintf(`{"statusCode":%d}`, code))}, nil
	}
	e.lam.SetInvokeHandler(fnName, e.blue, h)
	e.lam.SetInvokeHandler(fnName, live, h)
}

func (e *env) returns500(version string) {
	e.lam.SetInvokeHandler(fnName, version, func(string, []byte) (fakes.InvokeResult, error) {
		return fakes.InvokeResult{Payload: []byte(`{"statusCode":500,"body":"` + secret + `"}`)}, nil
	})
}

func (e *env) aliasState() (version string, weights map[string]float64) {
	e.t.Helper()
	out, err := e.lam.GetAlias(e.t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(fnName), Name: aws.String(live)})
	if err != nil {
		e.t.Fatal(err)
	}
	if out.RoutingConfig != nil {
		weights = out.RoutingConfig.AdditionalVersionWeights
	}
	return aws.ToString(out.FunctionVersion), weights
}

func (e *env) steps() []model.Step {
	e.t.Helper()
	s, err := e.store.ListSteps(e.t.Context(), pk, opID)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func kinds(steps []model.Step) string {
	var k []string
	for _, s := range steps {
		k = append(k, string(s.Kind)+":"+string(s.Status))
	}
	return strings.Join(k, " ")
}

func cfg() deployer.RolloutConfig { return deployer.DefaultRolloutConfig() }

// hookLambda records the RevisionId of every UpdateAlias and lets a test change
// the world between the read that decided a move and the call.
type hookLambda struct {
	*fakes.Lambda
	mu        sync.Mutex
	revisions []string
	before    func()
}

func (h *hookLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, opts ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	h.mu.Lock()
	h.revisions = append(h.revisions, aws.ToString(in.RevisionId))
	hook := h.before
	h.before = nil
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	return h.Lambda.UpdateAlias(ctx, in, opts...)
}

// nthThrottle throttles the n-th Invoke (1-based) and passes the rest through.
type nthThrottle struct {
	inner awsapi.LambdaInvoker
	n     int // first throttled call
	upTo  int // last throttled call; 0 means only n
	mu    sync.Mutex
	calls int
}

func (t *nthThrottle) Invoke(ctx context.Context, in *lambda.InvokeInput, opts ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	t.mu.Lock()
	t.calls++
	hit := t.calls >= t.n && t.calls <= max(t.n, t.upTo)
	t.mu.Unlock()
	if hit {
		return nil, &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded")}
	}
	return t.inner.Invoke(ctx, in, opts...)
}

func (e *env) invokedWith(qualifier string) int {
	n := 0
	for _, inv := range e.lam.Invocations(fnName) {
		if inv.Qualifier == qualifier {
			n++
		}
	}
	return n
}
