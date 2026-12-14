package alias_test

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

type fakesResult = fakes.InvokeResult

func validations(rec *telemetrytest.Recorder) []telemetrytest.Span {
	return rec.Named(telemetry.SpanValidate)
}

func TestValidateSpanForAPassedValidationWithTraffic(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 1, 1000)
	e.cw.set(e.green, 3, 1000)
	rec, ctx := telemetrytest.NewRecorder(t)
	b, err := e.ctl.Baseline(ctx, e.params(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.Rollout(ctx, e.params(true), b); err != nil {
		t.Fatal(err)
	}
	vs := validations(rec)
	if len(vs) < 3 {
		t.Fatalf("%d validate spans", len(vs))
	}
	base := vs[0] // the baseline
	base.RequireAttr(t, "validation.traffic_class", "with_traffic")
	base.RequireAttr(t, "validation.invocations", 1000)
	base.RequireAttr(t, "validation.cloudwatch_error", false)
	base.RequireNoAttr(t, "validation.healthcheck.status")
	var stage *telemetrytest.Span
	for _, s := range vs {
		if v, ok := s.Attr("validation.error_rate"); ok && v.AsFloat64() == 0.003 {
			s := s
			stage = &s
		}
	}
	if stage == nil {
		t.Fatal("no validate span with the green error rate")
	}
	stage.RequireAttr(t, "validation.traffic_class", "with_traffic")
	stage.RequireAttr(t, "validation.threshold", deployer.DefaultRolloutConfig().ErrorRateThreshold)
	stage.RequireAttr(t, "validation.healthcheck.status", 200)
	stage.RequireAttr(t, "validation.cloudwatch_error", false)
	stage.RequireAttr(t, "validation.decision", "promote")
	stage.RequireNoAttr(t, "error.class")
	for _, s := range vs {
		if s.ParentID != vs[0].ParentID {
			t.Fatalf("validate spans must be siblings under the run, got parents %s and %s", s.ParentID, vs[0].ParentID)
		}
	}
	telemetrytest.AssertNoValue(t, rec, secret)
}

func TestValidateSpanForLowTrafficHasNoErrorRate(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 4)
	rec, ctx := telemetrytest.NewRecorder(t)
	b, err := e.ctl.Baseline(ctx, e.params(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.Rollout(ctx, e.params(true), b); err != nil {
		t.Fatal(err)
	}
	for _, s := range validations(rec) {
		s.RequireAttr(t, "validation.traffic_class", "low")
		s.RequireNoAttr(t, "validation.error_rate")
		s.RequireNoAttr(t, "validation.threshold")
	}
}

// A failed healthcheck: the validate span carries the status, the decision and
// error.class, and the secret in the response body never reaches telemetry.
func TestValidateSpanForAFailedHealthcheckHasErrorClassAndNoSecret(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 10)
	rec, ctx := telemetrytest.NewRecorder(t)
	b, err := e.ctl.Baseline(ctx, e.params(true))
	if err != nil {
		t.Fatal(err)
	}
	e.failing(e.green)
	if _, err := e.ctl.Rollout(ctx, e.params(true), b); !errors.Is(err, alias.ErrHealthcheck) {
		t.Fatalf("err = %v", err)
	}
	vs := validations(rec)
	failed := vs[len(vs)-1]
	failed.RequireError(t, telemetry.ClassValidation)
	failed.RequireAttr(t, "validation.decision", "rollback")
	failed.RequireAttr(t, "validation.healthcheck.status", 500)
	failed.RequireAttr(t, "validation.traffic_class", "low")
	step := rec.One(t, telemetry.SpanStep)
	step.RequireAttr(t, "step.kind", "PREFLIGHT")
	step.RequireAttr(t, "step.status", "FAILED")
	step.RequireError(t, telemetry.ClassValidation)
	telemetrytest.AssertNoValue(t, rec, secret)
}

func TestValidateSpanMarksCloudWatchError(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.fail = errors.New("cloudwatch down")
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := e.ctl.Baseline(ctx, e.params(true)); !errors.Is(err, alias.ErrBaselineUnavailable) {
		t.Fatalf("err = %v", err)
	}
	s := validations(rec)[0]
	s.RequireAttr(t, "validation.cloudwatch_error", true)
	s.RequireError(t, telemetry.ClassValidation) // the contract's class, not CloudWatch's
	s.RequireNoAttr(t, "validation.decision")
}

func TestValidateSpanForCloudWatchFailureMidDeploy(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 1, 1000)
	b, err := e.ctl.Baseline(t.Context(), e.params(true))
	if err != nil {
		t.Fatal(err)
	}
	e.cw.fail = errors.New("down")
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := e.ctl.Rollout(ctx, e.params(true), b); err == nil {
		t.Fatal("want a rollback")
	}
	var found bool
	for _, s := range validations(rec) {
		if v, ok := s.Attr("validation.cloudwatch_error"); ok && v.AsBool() {
			found = true
			s.RequireAttr(t, "validation.decision", "rollback")
			s.RequireError(t, telemetry.ClassValidation)
		}
	}
	if !found {
		t.Fatal("no validate span marks the CloudWatch error")
	}
}

// The error rate a cumulative stage records is the one of the whole read (partial buckets included), not of the complete ones.
func TestValidateSpanOfACumulativeStageRecordsTheCumulativeRate(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	rec, ctx := telemetrytest.NewRecorder(t)
	w := alias.WindowRead{Cumulative: true, Min: 50, Errors: 1, Invocations: 1000, Datapoints: 2,
		CompleteErrors: 0, CompleteInvocations: 500, CompleteDatapoints: 1}
	if err := e.ctl.ValidateStageFromWindow(ctx, e.params(false), alias.Baseline{BlueVersion: "1", Traffic: telemetry.TrafficWithTraffic}, &w); err != nil {
		t.Fatal(err)
	}
	for _, s := range validations(rec) {
		if v, ok := s.Attr("validation.error_rate"); ok && v.AsFloat64() == 0.001 {
			s.RequireAttr(t, "validation.invocations", 1000)
			return
		}
	}
	t.Fatal("no validate span with the cumulative error rate 0.001")
}
