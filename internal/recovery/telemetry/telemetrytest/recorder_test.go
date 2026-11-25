package telemetrytest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

type telemetryCtx struct{ ctx context.Context }

const secret = "s3cr3t-sentinel-value"

// fakeTB records failures without failing the real test.
type fakeTB struct {
	testing.TB
	failed bool
}

func (f *fakeTB) Helper()               {}
func (f *fakeTB) Errorf(string, ...any) { f.failed = true }

func TestAssertNoValueFindsAValueInEveryPlace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		emit func(t *testing.T, rec *telemetrytest.Recorder, c telemetryCtx)
	}{
		{"attribute value", func(t *testing.T, rec *telemetrytest.Recorder, c telemetryCtx) {
			_, end := telemetry.Start(c.ctx, telemetry.SpanPlan, telemetry.FunctionName("fn-"+secret))
			end(nil)
		}},
		{"event attribute", func(t *testing.T, rec *telemetrytest.Recorder, c telemetryCtx) {
			ctx, end := telemetry.Start(c.ctx, telemetry.SpanPlan)
			telemetry.Event(ctx, telemetry.EventBlocked, telemetry.LambdaVersion(secret))
			end(nil)
		}},
		{"error message", func(t *testing.T, rec *telemetrytest.Recorder, c telemetryCtx) {
			_, end := telemetry.Start(c.ctx, telemetry.SpanPlan)
			end(errors.New("failed with " + secret))
		}},
		{"run attribute", func(t *testing.T, rec *telemetrytest.Recorder, c telemetryCtx) {
			_, end := telemetry.StartRun(c.ctx, telemetry.RunInfo{Service: secret, OpKind: model.OpKindDeploy}, "")
			end(nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec, ctx := telemetrytest.NewRecorder(t)
			tc.emit(t, rec, telemetryCtx{ctx})
			if len(telemetrytest.FindValue(rec, "unrelated", secret)) == 0 {
				t.Fatal("FindValue missed the forbidden value")
			}
			fake := &fakeTB{TB: t}
			telemetrytest.AssertNoValue(fake, rec, secret)
			if !fake.failed {
				t.Fatal("AssertNoValue did not fail")
			}
		})
	}
}

func TestAssertNoValueHasNoFalsePositives(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Service: "platform-test", Stage: "dev"}, "")
	_, endStep := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateCode, Function: "api"})
	endStep(errors.New("throttled"))
	endRun(nil)

	fake := &fakeTB{TB: t}
	telemetrytest.AssertNoValue(fake, rec, secret, "") // an empty value never matches
	if fake.failed {
		t.Fatal("AssertNoValue failed on clean spans")
	}
}
