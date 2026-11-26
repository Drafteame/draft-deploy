package lambda_test

import (
	"errors"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const secretValue = "s3cr3t-sentinel-env-value-98765"

func TestStepsEmitTheCatalogAttributes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	rec, ctx := telemetrytest.NewRecorder(t)
	e.lam.busy = 1 // the first step waits once
	if _, err := s.UpdateCode(ctx, e.code("ver-1")); err != nil {
		t.Fatal(err)
	}
	st := lambda.Settings{MemoryMB: 256, TimeoutSec: 20, Env: map[string]string{"TOKEN": secretValue}}
	if _, err := s.UpdateSettings(ctx, lambda.SettingsChange{Function: fnName, Settings: st}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Publish(ctx, lambda.Publish{Function: fnName, Want: lambda.Published{CodeSHA256: fakeSha(zipKey, "ver-1"), Settings: st}}); err != nil {
		t.Fatal(err)
	}

	steps := rec.Named(telemetry.SpanStep)
	if len(steps) != 3 {
		t.Fatalf("recovery.step spans = %d, want 3", len(steps))
	}
	root := trace.SpanFromContext(ctx).SpanContext().SpanID().String()
	for _, sp := range steps {
		if sp.ParentID != root {
			t.Fatalf("recovery.step must hang from the caller's span: %+v", sp)
		}
		sp.RequireAttr(t, "step.function", fnName)
		sp.RequireAttr(t, "step.status", "CONFIRMED")
		sp.RequireNoAttr(t, "error.class")
	}
	code, cfg, pub := steps[0], steps[1], steps[2]
	code.RequireAttr(t, "step.kind", "UPDATE_CODE")
	code.RequireAttr(t, "lambda.code_sha256", fakeSha(zipKey, "ver-1"))
	code.RequireAttr(t, "step.wait.polls", 1)     // it waited for the busy function
	if got := len(rec.Children(code)); got != 3 { // intent, wait, confirm
		t.Fatalf("UPDATE_CODE children = %d, want intent, wait and confirm", got)
	}
	cfg.RequireAttr(t, "step.kind", "UPDATE_PUBLISHED_CONFIG")
	cfg.RequireAttr(t, "lambda.memory_mb", 256)
	cfg.RequireAttr(t, "lambda.timeout_s", 20)
	cfg.RequireNoAttr(t, "step.wait.polls")
	pub.RequireAttr(t, "step.kind", "PUBLISH_VERSION")
	pub.RequireAttr(t, "lambda.version", "1")
	pub.RequireAttr(t, "lambda.code_sha256", fakeSha(zipKey, "ver-1"))
	telemetrytest.AssertNoValue(t, rec, secretValue)
}

func TestStepErrorsCarryTheirClass(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	rec, ctx := telemetrytest.NewRecorder(t)
	e.prepare(s, 256)

	// $LATEST is not what the package asks: validation, and the value stays out.
	st := lambda.Settings{MemoryMB: 999, Env: map[string]string{"TOKEN": secretValue}}
	if _, err := s.Publish(ctx, lambda.Publish{Function: fnName, Want: lambda.Published{CodeSHA256: fakeSha(zipKey, "ver-1"), Settings: st}}); err == nil {
		t.Fatal("want an error")
	}
	sp := rec.One(t, telemetry.SpanStep)
	sp.RequireError(t, telemetry.ClassValidation)
	sp.RequireAttr(t, "step.status", "FAILED")
	telemetrytest.AssertNoValue(t, rec, secretValue)
}

func TestUnknownAfterTheCallIsALostResponse(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps()
	e.lam.stuck = true
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := s.UpdateSettings(ctx, lambda.SettingsChange{Function: fnName, Settings: lambda.Settings{MemoryMB: 256}}); !errors.Is(err, engine.ErrResultUnknown) {
		t.Fatalf("err = %v", err)
	}
	sp := rec.One(t, telemetry.SpanStep)
	sp.RequireError(t, telemetry.ClassLostResponse)
	sp.RequireAttr(t, "step.status", "UNKNOWN")
}

func TestErrorClasses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err   error
		class string
	}{
		{lambda.ErrInvalidParams, telemetry.ClassValidation},
		{lambda.ErrVersionIDRequired, telemetry.ClassValidation},
		{lambda.ErrUpdateFailed, telemetry.ClassValidation},
		{lambda.ErrLatestMismatch, telemetry.ClassValidation},
		{lambda.ErrPublishedMismatch, telemetry.ClassValidation},
		{lambda.ErrBusy, telemetry.ClassConflict},
	} {
		if got := telemetry.ClassifyError(tc.err); got != tc.class {
			t.Errorf("%v: class = %q, want %q", tc.err, got, tc.class)
		}
	}
}
