package lambda_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table  = "recovery-test"
	opID   = "op-1"
	fnName = "svc-dev-handler"
	bucket = "pkg-bucket"
	zipKey = "packages/svc/dev/abc/handler.zip"
)

var pk = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

func init() {
	// What B1's fake returns when it loses a response is the ambiguous result
	// the SPEC describes; telemetry learns it like production code does.
	telemetry.RegisterLostResponse(fakes.ErrResponseLost)
}

// fakeSha is what the fake reports as CodeSha256 for a ZIP read from S3.
func fakeSha(key, version string) string { return fmt.Sprintf("s3:%s/%s@%s", bucket, key, version) }

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	Sleeps []time.Duration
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
	c.Sleeps = append(c.Sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

// guardLease wraps the real lease so a test can make the guard refuse.
type guardLease struct {
	*store.Lease
	mu  sync.Mutex
	err error
}

func (l *guardLease) Guard() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return l.err
	}
	return l.Lease.Guard()
}

func (l *guardLease) refuse(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.err = err
}

// probe puts a few behaviors of the real service in front of the fake, which
// applies every update instantly: an update that takes a while, one that fails
// afterwards, a published version that is not what was asked, and a record of
// the per-call options of the mutating calls.
type probe struct {
	*fakes.Lambda
	mu       sync.Mutex
	busy     int  // reads of $LATEST that still say InProgress
	stuck    bool // after a mutation, $LATEST stays InProgress forever
	failed   bool // after a mutation, $LATEST reports Failed
	mutated  bool
	tamper   func(*lambdatypes.FunctionConfiguration) // applied to reads of a published version
	attempts map[string]int
}

func (p *probe) record(method string, opts []func(*awslambda.Options)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mutated = true
	var o awslambda.Options
	for _, f := range opts {
		f(&o)
	}
	if p.attempts == nil {
		p.attempts = map[string]int{}
	}
	p.attempts[method] = o.RetryMaxAttempts
}

func (p *probe) UpdateFunctionCode(ctx context.Context, in *awslambda.UpdateFunctionCodeInput, opts ...func(*awslambda.Options)) (*awslambda.UpdateFunctionCodeOutput, error) {
	p.record("UpdateFunctionCode", opts)
	return p.Lambda.UpdateFunctionCode(ctx, in, opts...)
}

func (p *probe) UpdateFunctionConfiguration(ctx context.Context, in *awslambda.UpdateFunctionConfigurationInput, opts ...func(*awslambda.Options)) (*awslambda.UpdateFunctionConfigurationOutput, error) {
	p.record("UpdateFunctionConfiguration", opts)
	return p.Lambda.UpdateFunctionConfiguration(ctx, in, opts...)
}

func (p *probe) PublishVersion(ctx context.Context, in *awslambda.PublishVersionInput, opts ...func(*awslambda.Options)) (*awslambda.PublishVersionOutput, error) {
	p.record("PublishVersion", opts)
	return p.Lambda.PublishVersion(ctx, in, opts...)
}

func (p *probe) GetFunction(ctx context.Context, in *awslambda.GetFunctionInput, opts ...func(*awslambda.Options)) (*awslambda.GetFunctionOutput, error) {
	out, err := p.Lambda.GetFunction(ctx, in, opts...)
	if err != nil {
		return out, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	q := aws.ToString(in.Qualifier)
	if q == "" || q == "$LATEST" {
		switch {
		case p.mutated && p.stuck:
			out.Configuration.LastUpdateStatus = lambdatypes.LastUpdateStatusInProgress
		case p.mutated && p.failed:
			out.Configuration.LastUpdateStatus = lambdatypes.LastUpdateStatusFailed
			out.Configuration.LastUpdateStatusReasonCode = lambdatypes.LastUpdateStatusReasonCodeInvalidImage
		case p.busy > 0:
			p.busy--
			out.Configuration.LastUpdateStatus = lambdatypes.LastUpdateStatusInProgress
		}
	} else if p.tamper != nil {
		p.tamper(out.Configuration)
	}
	return out, nil
}

type env struct {
	t     *testing.T
	clock *fakeClock
	ddb   *fakeddb.DynamoDB
	store *store.Store
	lease *guardLease
	lam   *probe
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, clock: &fakeClock{now: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}, ddb: fakeddb.NewDynamoDB(table)}
	e.ddb.Now = e.clock.Now
	s, err := store.New(e.ddb, table, store.WithClock(e.clock.Now))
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
	e.lease = &guardLease{Lease: l}
	e.lam = &probe{Lambda: fakes.NewLambda(e.clock.Now)}
	if _, err := e.lam.CreateFunction(t.Context(), &awslambda.CreateFunctionInput{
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
	en, err := engine.New(e.t.Context(), engine.Config{
		PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock,
		Retry: engine.Policy{Rand: func() float64 { return 0 }},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return en
}

func (e *env) steps() *lambda.Steps { return e.stepsOn(e.engine(), e.lam) }

func (e *env) stepsOn(r lambda.Runner, api awsapi.Lambda) *lambda.Steps {
	e.t.Helper()
	s, err := lambda.New(lambda.Config{Engine: r, Lambda: api, OpID: opID, Clock: e.clock, PollInterval: 2 * time.Second, ReadyTimeout: 10 * time.Second})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) code(version string) lambda.Code {
	return lambda.Code{Function: fnName, Bucket: bucket, Key: zipKey, ObjectVersion: version, CodeSHA256: fakeSha(zipKey, version)}
}

func (e *env) ledger() []model.Step {
	e.t.Helper()
	s, err := e.store.ListSteps(e.t.Context(), pk, opID)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// latest reads $LATEST straight from the fake (not an AWS call of a step).
func (e *env) latest() *lambdatypes.FunctionConfiguration {
	e.t.Helper()
	out, err := e.lam.Lambda.GetFunction(e.t.Context(), &awslambda.GetFunctionInput{FunctionName: aws.String(fnName)})
	if err != nil {
		e.t.Fatal(err)
	}
	return out.Configuration
}

func (e *env) versions() []lambdatypes.FunctionConfiguration {
	e.t.Helper()
	out, err := e.lam.Lambda.ListVersionsByFunction(e.t.Context(), &awslambda.ListVersionsByFunctionInput{FunctionName: aws.String(fnName)})
	if err != nil {
		e.t.Fatal(err)
	}
	var vs []lambdatypes.FunctionConfiguration
	for _, v := range out.Versions {
		if aws.ToString(v.Version) != "$LATEST" {
			vs = append(vs, v)
		}
	}
	return vs
}

func (e *env) want(memory int32) lambda.Published {
	return lambda.Published{CodeSHA256: fakeSha(zipKey, "ver-1"), Settings: lambda.Settings{MemoryMB: memory}}
}

// prepare puts the verified code and the memory on $LATEST.
func (e *env) prepare(s *lambda.Steps, memory int32) {
	e.t.Helper()
	if _, err := s.UpdateCode(e.t.Context(), e.code("ver-1")); err != nil {
		e.t.Fatalf("UpdateCode: %v", err)
	}
	if _, err := s.UpdateSettings(e.t.Context(), lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: memory}}); err != nil {
		e.t.Fatalf("UpdateSettings: %v", err)
	}
}
