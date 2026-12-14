package engine_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"go.opentelemetry.io/contrib/instrumentation/github.com/aws/aws-sdk-go-v2/otelaws"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Drafteame/draft-deploy/internal/pkg/otel"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// tracedDynamoDB sends every TransactWriteItems of the ledger through a REAL
// DynamoDB client with the otelaws middleware (pointed at an httptest server),
// then applies it to the fake. It is the shape production has: the span of the
// AWS call is created by the middleware from the ctx the store passes.
type tracedDynamoDB struct {
	awsapi.DynamoDB
	real *dynamodb.Client
}

func (d tracedDynamoDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if _, err := d.real.TransactWriteItems(ctx, in); err != nil {
		return nil, err
	}
	return d.DynamoDB.TransactWriteItems(ctx, in, opts...)
}

// The AWS call of an INTENT or a CONFIRM write must be a child of the phase span
// (recovery.step.intent / recovery.step.confirm), not of the step or of the run.
func TestLedgerWriteSpansHangFromTheirPhase(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	awsRec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(awsRec), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	cfg := aws.Config{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
		BaseEndpoint: aws.String(srv.URL),
	}
	otelaws.AppendMiddlewares(&cfg.APIOptions, otelaws.WithTracerProvider(tp))
	real := dynamodb.NewFromConfig(cfg)

	e := newEnv(t, func(fake awsapi.DynamoDB) awsapi.DynamoDB { return tracedDynamoDB{DynamoDB: fake, real: real} })
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := e.engine().Run(ctx, e.spec(256)); err != nil {
		t.Fatal(err)
	}

	step := rec.One(t, telemetry.SpanStep)
	phases := map[string]string{} // span id -> phase name
	for _, c := range rec.Children(step) {
		phases[c.SpanID] = c.Name
	}
	var parents []string
	for _, s := range awsRec.Ended() {
		if s.Name() != "DynamoDB.TransactWriteItems" {
			continue
		}
		parents = append(parents, phases[s.Parent().SpanID().String()])
	}
	want := []string{telemetry.SpanStepIntent.String(), telemetry.SpanStepConfirm.String()}
	if len(parents) < 2 {
		t.Fatalf("recorded %d TransactWriteItems spans, want INTENT and CONFIRM", len(parents))
	}
	got := parents[len(parents)-2:] // newEnv itself wrote (create state, acquire) before the step
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parent of ledger write %d = %q, want %q (all parents: %q)", i, got[i], want[i], parents)
		}
	}
}

// In the default detail an AWS call is not a span: the calls of a step are
// counted into its function span (aws.calls, aws.retries, aws.throttles), and
// into the run. The first answer of the server is a throttle, so the INTENT
// write takes two attempts.
func TestLedgerCallsAreCountedInTheFunctionSpan(t *testing.T) {
	t.Parallel()
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		if requests.Add(1) == 1 {
			w.Header().Set("X-Amzn-Errortype", "ThrottlingException")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"com.amazonaws.dynamodb.v20120810#ThrottlingException","message":"slow down"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	cfg := aws.Config{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
		BaseEndpoint: aws.String(srv.URL),
		Retryer: func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 3
				o.RateLimiter = ratelimit.None
				o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			})
		},
	}
	otel.AppendCountingMiddlewares(&cfg.APIOptions)
	real := dynamodb.NewFromConfig(cfg)

	e := newEnv(t, func(fake awsapi.DynamoDB) awsapi.DynamoDB { return tracedDynamoDB{DynamoDB: fake, real: real} })
	requests.Store(0) // newEnv's own writes went through the server too: the throttle is for the first write of the step
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy, Service: "svc", Stage: "dev"}, "")
	if _, err := e.engine().Run(ctx, e.spec(256)); err != nil {
		t.Fatal(err)
	}
	endRun(nil)

	if n := len(rec.Spans()); n != 3 { // deploy, deploy.publish, deploy.function
		t.Fatalf("exported %d spans, want deploy, deploy.publish and deploy.function: %s", n, rec.Tree())
	}
	fn := rec.One(t, telemetry.SpanFunction)
	fn.RequireAttr(t, "function.name", fnName)
	fn.RequireAttr(t, "aws.calls", int64(2))     // INTENT and CONFIRM
	fn.RequireAttr(t, "aws.retries", int64(1))   // the throttled attempt
	fn.RequireAttr(t, "aws.throttles", int64(1)) //
	fn.RequireAttr(t, "phase.steps", int64(1))
	rec.One(t, telemetry.SpanRun).RequireAttr(t, "aws.calls", int64(2))
}
