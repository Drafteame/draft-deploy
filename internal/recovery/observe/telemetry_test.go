package observe_test

import (
	"go.opentelemetry.io/otel/codes"

	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const envSentinel = "SENTINEL-ENV-SECRET-c41b7e90"

// secretFunction creates fn with a secret in its environment and a live alias.
func secretFunction(t *testing.T, l *fakes.Lambda, name string) {
	t.Helper()
	if _, err := l.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(name), Runtime: types.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123:role/r"), MemorySize: aws.Int32(256), Timeout: aws.Int32(15),
		Environment: &types.Environment{Variables: map[string]string{"TOKEN": envSentinel}},
		Code:        &types.FunctionCode{ZipFile: []byte("code-" + name)},
	}); err != nil {
		t.Fatal(err)
	}
	makeAlias(t, l, name, publish(t, l, name), nil)
}

func TestObserveSpansTreeAndAttributes(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	l := newFake()
	secretFunction(t, l, "svc-dev-a")
	secretFunction(t, l, "svc-dev-b")
	targets := []observe.Target{{Key: "a", Name: "svc-dev-a"}, {Key: "b", Name: "svc-dev-b"}}

	snap, err := observe.Observe(ctx, l, aliasLive, targets)
	if err != nil {
		t.Fatal(err)
	}

	obs := rec.One(t, telemetry.SpanObserve)
	obs.RequireAttr(t, "observe.functions.count", 2)
	want := "recovery.observe\n  recovery.observe.function\n  recovery.observe.function\n"
	if got := rec.Tree(); got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	kids := rec.Children(obs)
	if len(kids) != 2 {
		t.Fatalf("got %d function spans", len(kids))
	}
	for _, k := range kids {
		name := k.String("function.name")
		var key string
		switch name {
		case "svc-dev-a":
			key = "a"
		case "svc-dev-b":
			key = "b"
		default:
			t.Fatalf("unexpected function.name %q", name)
		}
		k.RequireAttr(t, "lambda.code_sha256", snap.Functions[key].CodeSHA256)
		k.RequireAttr(t, "lambda.memory_mb", 256)
		k.RequireAttr(t, "lambda.timeout_s", 15)
	}
	telemetrytest.AssertNoValue(t, rec, envSentinel, "TOKEN")
}

func TestObserveSpanOfAbsentFunctionHasOnlyItsName(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	_, err := observe.Observe(ctx, newFake(), aliasLive, []observe.Target{{Key: "k", Name: "svc-dev-new"}})
	if err != nil {
		t.Fatal(err)
	}
	fn := rec.One(t, telemetry.SpanObserveFunction)
	fn.RequireAttr(t, "function.name", "svc-dev-new")
	fn.RequireNoAttr(t, "lambda.memory_mb")
	fn.RequireNoAttr(t, "lambda.code_sha256")
	if fn.StatusCode != 0 {
		t.Fatalf("absent function is information, not an error: %v", fn.StatusCode)
	}
}

func TestObserveSpanHangsFromRun(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy}, "")
	if _, err := observe.Observe(ctx, newFake(), aliasLive, nil); err != nil {
		t.Fatal(err)
	}
	endRun(nil)
	if got, want := rec.Tree(), "deploy\n  recovery.observe\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	rec.One(t, telemetry.SpanObserve).RequireAttr(t, "observe.functions.count", 0)
}

func TestObserveSpansOnAccessDenied(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	l := newFake()
	secretFunction(t, l, "svc-dev-a")
	l.RejectNext("GetFunction", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not allowed"})

	if _, err := observe.Observe(ctx, l, aliasLive, []observe.Target{{Key: "a", Name: "svc-dev-a"}}); err == nil {
		t.Fatal("want error")
	}
	rec.One(t, telemetry.SpanObserve).RequireError(t, telemetry.ClassPermission)
	fn := rec.One(t, telemetry.SpanObserveFunction)
	fn.RequireError(t, telemetry.ClassPermission)
	fn.RequireAttr(t, "function.name", "svc-dev-a")
	telemetrytest.AssertNoValue(t, rec, envSentinel)
}

func TestObserveSpanInvalidInputIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := observe.Observe(ctx, newFake(), "", nil); !errors.Is(err, observe.ErrInvalidInput) {
		t.Fatalf("got %v", err)
	}
	rec.One(t, telemetry.SpanObserve).RequireError(t, telemetry.ClassValidation)
	if n := len(rec.Named(telemetry.SpanObserveFunction)); n != 0 {
		t.Fatalf("got %d function spans for an invalid input", n)
	}
}

func TestObserveSpanCanceledContext(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	l := newFake()
	secretFunction(t, l, "svc-dev-a")
	if _, err := observe.Observe(ctx, l, aliasLive, []observe.Target{{Key: "a", Name: "svc-dev-a"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	// A cancellation alone does not mark a span below the deploy span: the deploy span decides.
	if rec.One(t, telemetry.SpanObserve).StatusCode == codes.Error {
		t.Fatal("a canceled span must not be marked")
	}
	for _, fn := range rec.Named(telemetry.SpanObserveFunction) {
		if fn.StatusCode == codes.Error {
			t.Fatal("a canceled span must not be marked")
		}
	}
}

func TestObserveWithoutProviderIsUnchanged(t *testing.T) {
	t.Parallel()
	l := newFake()
	secretFunction(t, l, "svc-dev-a")
	snap, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "a", Name: "svc-dev-a"}})
	if err != nil || !snap.Functions["a"].Exists {
		t.Fatalf("got %+v, %v", snap, err)
	}
}

func TestObserveSpanVanishedFunctionIsNotFound(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	l, _ := liveFn(t, "fn")
	h := &hook{Lambda: l}
	h.getAlias = func(*lambda.GetAliasOutput, error) (*lambda.GetAliasOutput, error) {
		deleteFn(t, l, "fn")
		return l.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String("fn"), Name: aws.String(aliasLive)})
	}
	if _, err := observe.Observe(ctx, h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}}); !errors.Is(err, observe.ErrFunctionVanished) {
		t.Fatalf("got %v", err)
	}
	rec.One(t, telemetry.SpanObserve).RequireError(t, telemetry.ClassNotFound)
	rec.One(t, telemetry.SpanObserveFunction).RequireError(t, telemetry.ClassNotFound)
}

func TestObserveSpanAliasVersionNotListedIsConflict(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	l, _ := liveFn(t, "fn")
	h := &hook{Lambda: l}
	h.listVersions = func(out *lambda.ListVersionsByFunctionOutput, err error) (*lambda.ListVersionsByFunctionOutput, error) {
		return truncateLast(out), err
	}
	if _, err := observe.Observe(ctx, h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}}); !errors.Is(err, observe.ErrAliasVersionNotListed) {
		t.Fatalf("got %v", err)
	}
	rec.One(t, telemetry.SpanObserve).RequireError(t, telemetry.ClassConflict)
	rec.One(t, telemetry.SpanObserveFunction).RequireError(t, telemetry.ClassConflict)
}
