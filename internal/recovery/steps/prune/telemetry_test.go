package prune

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"
	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const sentinelFn = "SENTINEL-FUNCTION-NAME-a91f3c"

func TestPruneSpanCountsDeletedAndKept(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := &fakeLambda{versions: map[string][]string{sentinelFn: versions(12), "b": versions(7)}}
	res := Prune(ctx, f, f, []Function{
		obs(Function{Name: sentinelFn, Baseline: "2", OpenVersions: []string{"12", "1"}}),
		obs(Function{Name: "b", Baseline: "1"}),
	})
	var deleted int64
	for _, r := range res {
		deleted += int64(len(r.Deleted))
	}

	sp := rec.One(t, telemetry.SpanPrune)
	sp.RequireAttr(t, "prune.deleted", deleted)
	sp.RequireAttr(t, "prune.kept.baseline", 2)
	sp.RequireAttr(t, "prune.kept.open_op", 2)
	if sp.StatusCode != 0 {
		t.Fatalf("clean prune must not be an error: %v", sp.StatusCode)
	}
	if got, want := rec.Tree(), "recovery.prune\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	telemetrytest.AssertNoValue(t, rec, sentinelFn)
}

func TestPruneSpanHangsFromRun(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy}, "")
	f := &fakeLambda{versions: map[string][]string{"fn": versions(3)}}
	Prune(ctx, f, f, []Function{obs(Function{Name: "fn"})})
	endRun(nil)
	if got, want := rec.Tree(), "deploy\n  recovery.prune\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	rec.One(t, telemetry.SpanPrune).RequireAttr(t, "prune.deleted", 0)
}

func TestPruneSpanWithNoFunctions(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	Prune(ctx, &fakeLambda{}, &fakeLambda{}, nil)
	sp := rec.One(t, telemetry.SpanPrune)
	sp.RequireAttr(t, "prune.deleted", 0)
	sp.RequireAttr(t, "prune.kept.baseline", 0)
	sp.RequireAttr(t, "prune.kept.open_op", 0)
}

func TestPruneSpanDeleteFailureKeepsCountsAndSetsError(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := &fakeLambda{versions: map[string][]string{"a": versions(8)}, failOn: map[string]bool{"a:2": true}}
	res := Prune(ctx, f, f, []Function{obs(Function{Name: "a"})})
	sp := rec.One(t, telemetry.SpanPrune)
	sp.RequireError(t, telemetry.ClassUnknown)
	sp.RequireAttr(t, "prune.deleted", int64(len(res[0].Deleted)))
}

func TestPruneSpanListThrottleIsThrottleClass(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := &fakeLambda{versions: map[string][]string{"b": versions(7)}, listErr: map[string]error{
		"a": &smithy.GenericAPIError{Code: "TooManyRequestsException", Message: "slow down"},
	}}
	Prune(ctx, f, f, []Function{obs(Function{Name: "a"}), obs(Function{Name: "b"})})
	sp := rec.One(t, telemetry.SpanPrune)
	sp.RequireError(t, telemetry.ClassThrottle)
	sp.RequireAttr(t, "prune.deleted", 2) // b was still pruned
}

func TestPruneSpanInputsNotObservedIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := &fakeLambda{versions: map[string][]string{"fn": versions(9)}}
	Prune(ctx, f, f, []Function{{Name: "fn"}})
	sp := rec.One(t, telemetry.SpanPrune)
	sp.RequireError(t, telemetry.ClassValidation)
	sp.RequireAttr(t, "prune.deleted", 0)
}

func TestPruneSpanInvalidProtectedVersionIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := &fakeLambda{versions: map[string][]string{"fn": versions(9)}}
	Prune(ctx, f, f, []Function{obs(Function{Name: "fn", Baseline: "not-a-number"})})
	rec.One(t, telemetry.SpanPrune).RequireError(t, telemetry.ClassValidation)
}

func TestPruneSpanCanceledContext(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	f := &fakeLambda{versions: map[string][]string{"fn": versions(9)}}
	Prune(ctx, f, f, []Function{obs(Function{Name: "fn"})})
	// A cancellation alone does not mark a span below the deploy span: the deploy span decides.
	if rec.One(t, telemetry.SpanPrune).StatusCode == codes.Error {
		t.Fatal("a canceled span must not be marked")
	}
}

func TestPruneWithoutProviderIsUnchanged(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{versions: map[string][]string{"fn": versions(8)}}
	res := Prune(t.Context(), f, f, []Function{obs(Function{Name: "fn"})})
	if len(res) != 1 || len(res[0].Deleted) != 3 {
		t.Fatalf("got %+v", res)
	}
}

type panicLister struct{}

func (panicLister) ListVersionsByFunction(context.Context, *lambda.ListVersionsByFunctionInput, ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	panic("boom-sentinel")
}

func TestPruneSpanMarksPanicAndRepanics(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	func() {
		defer func() {
			if r := recover(); r != "boom-sentinel" {
				t.Fatalf("recovered %v, want the original panic value", r)
			}
		}()
		Prune(ctx, panicLister{}, &fakeLambda{}, []Function{obs(Function{Name: "fn"})})
	}()
	sp := rec.One(t, telemetry.SpanPrune)
	if sp.StatusCode != codes.Error {
		t.Fatalf("status %v, want Error", sp.StatusCode)
	}
}
