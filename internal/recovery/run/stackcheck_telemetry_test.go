package run_test

import (
	"context"
	"errors"
	"testing"

	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// M1 owns no span: the stack check runs inside S6's recovery.onboard. What it
// owes the trace is the classification of its errors, so that S6's
// telemetry.EndWith (SetError) writes the right error.class. These tests play
// S6: they run the check inside recovery.onboard and read what lands in the span.
func inOnboard(ctx context.Context, check func(context.Context) error) error {
	return runOnboard(ctx, check)
}

func runOnboard(ctx context.Context, check func(context.Context) error) (err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanOnboard)
	defer telemetry.EndWith(end, &err)()
	return check(ctx)
}

func TestTelemetryStackPresentIsConflict(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	cfn := fakes.NewCloudFormation()
	cfn.AddStack(stack, cfntypes.StackStatusUpdateComplete)
	err := inOnboard(ctx, func(c context.Context) error { return run.CheckNoStack(c, cfn, stack) })
	if !errors.Is(err, run.ErrStackExists) {
		t.Fatalf("err = %v", err)
	}
	rec.One(t, telemetry.SpanOnboard).RequireError(t, telemetry.ClassConflict)
}

func TestTelemetryStackAbsentIsClean(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	if err := inOnboard(ctx, func(c context.Context) error { return run.CheckNoStack(c, fakes.NewCloudFormation(), stack) }); err != nil {
		t.Fatal(err)
	}
	s := rec.One(t, telemetry.SpanOnboard)
	if s.StatusCode == codes.Error {
		t.Fatalf("a missing stack must not mark the span as failed")
	}
	s.RequireNoAttr(t, "error.class")
}

func TestTelemetryAWSErrorKeepsItsClass(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err   error
		class string
	}{
		"access denied": {apiErr("AccessDenied", "nope"), telemetry.ClassPermission},
		"throttling":    {apiErr("Throttling", "Rate exceeded"), telemetry.ClassThrottle},
		"5xx":           {apiErr("InternalFailure", "boom"), telemetry.ClassServer5xx},
		"canceled":      {context.Canceled, telemetry.ClassCanceled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec, ctx := telemetrytest.NewRecorder(t)
			cfn := &failingCFN{inner: fakes.NewCloudFormation(), err: tc.err}
			err := inOnboard(ctx, func(c context.Context) error { return run.CheckNoStack(c, cfn, stack) })
			if !errors.Is(err, run.ErrStackUnverified) || errors.Is(err, run.ErrStackExists) {
				t.Fatalf("err = %v", err)
			}
			if tc.class == telemetry.ClassCanceled { // below the deploy span a cancellation alone does not mark a span
				if got := rec.One(t, telemetry.SpanOnboard).StatusCode; got == codes.Error {
					t.Fatalf("a canceled onboard span has status %v, want it unmarked", got)
				}
				return
			}
			rec.One(t, telemetry.SpanOnboard).RequireError(t, tc.class)
		})
	}
}

func TestTelemetryBadInputAndUnexpectedResponseAreValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	_ = inOnboard(ctx, func(c context.Context) error { return run.CheckNoStack(c, fakes.NewCloudFormation(), "") })
	_ = inOnboard(ctx, func(c context.Context) error {
		return run.CheckFunctionsNotManagedByStack(c, newLambda(t, nil), fakes.NewCloudFormation(), nil)
	})
	spans := rec.Named(telemetry.SpanOnboard)
	if len(spans) != 2 {
		t.Fatalf("spans = %d", len(spans))
	}
	for _, s := range spans {
		s.RequireError(t, telemetry.ClassValidation)
	}
}

func TestTelemetryFunctionTagStackPresentIsConflictAndLeaksNothing(t *testing.T) {
	t.Parallel()
	const secret = "S3CR3T-tag-value-do-not-leak"
	rec, ctx := telemetrytest.NewRecorder(t)
	l := newLambda(t, map[string]map[string]string{"fn-a": {cfnTag: "custom-dev", "api-key": secret}})
	cfn := fakes.NewCloudFormation()
	cfn.AddStack("custom-dev", cfntypes.StackStatusCreateComplete)
	err := inOnboard(ctx, func(c context.Context) error {
		return run.CheckFunctionsNotManagedByStack(c, l, cfn, []string{"fn-a"})
	})
	var se *run.StackExistsError
	if !errors.As(err, &se) || se.Name != "custom-dev" || se.Function != "fn-a" {
		t.Fatalf("err = %v", err)
	}
	rec.One(t, telemetry.SpanOnboard).RequireError(t, telemetry.ClassConflict)
	telemetrytest.AssertNoValue(t, rec, secret)
}
