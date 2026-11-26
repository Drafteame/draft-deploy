package alias_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func (e *env) currentRevision() string {
	e.t.Helper()
	out, err := e.lam.GetAlias(e.t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(fnName), Name: aws.String(live)})
	if err != nil {
		e.t.Fatal(err)
	}
	return aws.ToString(out.RevisionId)
}

func (e *env) forwardNoGate(percent int) alias.Move {
	m := alias.Move{Function: fnName, Alias: live, Version: e.green, From: e.blue, GreenPercent: percent, NoHealthcheck: true}
	if percent < 100 {
		m.Blue = e.blue
	}
	return m
}

func TestUpdateAliasCarriesTheRevisionIdReadWhenDeciding(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	h := &hookLambda{Lambda: e.lam}
	want := e.currentRevision()
	if _, err := e.controllerWith(h, nil).MoveAlias(t.Context(), e.forwardNoGate(100)); err != nil {
		t.Fatal(err)
	}
	if len(h.revisions) != 1 || h.revisions[0] != want || want == "" {
		t.Fatalf("revisions = %v, want [%q]", h.revisions, want)
	}
}

// Somebody moves the alias between our read and UpdateAlias: AWS answers 412, the
// engine reads the alias and, as the desired state is not there, closes FAILED.
func TestAliasChangedBetweenReadAndUpdateIsFailed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	third := e.publish()
	h := &hookLambda{Lambda: e.lam}
	h.before = func() {
		if _, err := e.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(fnName), Name: aws.String(live), FunctionVersion: aws.String(third)}); err != nil {
			t.Error(err)
		}
	}
	_, err := e.controllerWith(h, nil).MoveAlias(t.Context(), e.forwardNoGate(100))
	var sf *engine.StepFailedError
	if !errors.As(err, &sf) || !errors.Is(err, engine.ErrNotApplied) {
		t.Fatalf("err = %v, want FAILED with ErrNotApplied", err)
	}
	if v, _ := e.aliasState(); v != third {
		t.Fatalf("alias = %s: our move must not overwrite theirs", v)
	}
	if got := kinds(e.steps()); got != "UPDATE_ALIAS:FAILED" {
		t.Fatalf("steps = %s", got)
	}
}

// The concurrent change was exactly what we wanted: the 412 is resolved by
// reading the alias and the step is CONFIRMED.
func TestAliasAlreadyMovedToTheDesiredStateByAnotherIsConfirmedByVerify(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	h := &hookLambda{Lambda: e.lam}
	h.before = func() {
		if _, err := e.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(fnName), Name: aws.String(live), FunctionVersion: aws.String(e.green)}); err != nil {
			t.Error(err)
		}
	}
	res, err := e.controllerWith(h, nil).MoveAlias(t.Context(), e.forwardNoGate(100))
	if err != nil || res.Status != model.StepConfirmed || !res.AlreadyApplied {
		t.Fatalf("res = %+v err = %v", res, err)
	}
}

func TestLowTrafficWithOneErrorRollsBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 10)
	e.cw.set(e.green, 1, 10)
	b, err := e.ctl.Baseline(t.Context(), e.params(true))
	if err != nil || b.Traffic != telemetry.TrafficLow {
		t.Fatalf("baseline %+v %v", b, err)
	}
	out, err := e.ctl.Rollout(t.Context(), e.params(true), b)
	if !errors.Is(err, alias.ErrValidation) || !out.RolledBack {
		t.Fatalf("out=%+v err=%v", out, err)
	}
}

func TestWithTrafficAndNoDatapointsForTheNewVersionRollsBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 1000) // green has no datapoints at all
	b, _ := e.ctl.Baseline(t.Context(), e.params(true))
	out, err := e.ctl.Rollout(t.Context(), e.params(true), b)
	if !errors.Is(err, alias.ErrValidation) || !out.RolledBack {
		t.Fatalf("out=%+v err=%v", out, err)
	}
}

// X5 deletes only after VALIDATE_SERVICE CONFIRMED: a failing one must be FAILED.
func TestFailedServiceValidationIsFailedNeverConfirmed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.failing(live)
	err := e.ctl.ValidateService(t.Context(), e.params(true), alias.Baseline{})
	if !errors.Is(err, alias.ErrHealthcheck) {
		t.Fatalf("err = %v", err)
	}
	if got := kinds(e.steps()); got != "VALIDATE_SERVICE:FAILED" {
		t.Fatalf("steps = %s", got)
	}
}

// A new alias whose service validation fails stays on the new version with no
// rollback (there is nothing to restore; R1 blocks the operation).
func TestNewAliasWithFailingServiceValidationStaysAndIsFailed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	b, err := e.ctl.Baseline(t.Context(), e.params(true))
	if err != nil {
		t.Fatal(err)
	}
	e.failing(live)
	out, err := e.ctl.Rollout(t.Context(), e.params(true), b)
	if !errors.Is(err, alias.ErrHealthcheck) || out.RolledBack {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if got := kinds(e.steps()); got != "PREFLIGHT:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_SERVICE:FAILED" {
		t.Fatalf("steps = %s", got)
	}
	if v, _ := e.aliasState(); v != e.green {
		t.Fatalf("alias = %s", v)
	}
}

func TestNonJSONResponseWithRequiredHTTPStatusFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.lam.SetInvokeHandler(fnName, e.green, func(string, []byte) (fakesResult, error) {
		return fakesResult{Payload: []byte("<html>" + secret + "</html>")}, nil
	})
	p := e.params(true)
	p.Health.RequireHTTPStatus = true
	rec, ctx := telemetrytest.NewRecorder(t)
	if err := e.ctl.Preflight(ctx, p, alias.Baseline{}); !errors.Is(err, alias.ErrHealthcheck) {
		t.Fatalf("err = %v", err)
	}
	rec.One(t, telemetry.SpanValidate).RequireAttr(t, "validation.healthcheck.status", 502)
	telemetrytest.AssertNoValue(t, rec, secret)
}

func TestPassedResultsArePersistedInTheLedger(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 1000)
	e.cw.set(e.green, 1, 1000)
	b, _ := e.ctl.Baseline(t.Context(), e.params(true))
	if _, err := e.ctl.Rollout(t.Context(), e.params(true), b); err != nil {
		t.Fatal(err)
	}
	steps := e.steps()
	if got := steps[0].Result; got != `{"healthcheck":"passed","status":200}` {
		t.Fatalf("PREFLIGHT result = %s", got)
	}
	if last := steps[len(steps)-1]; last.Kind != model.StepValidateService || last.Result != `{"healthcheck":"passed"}` {
		t.Fatalf("last step = %+v", last)
	}
	if got := steps[2].Result; got != `{"decision":"promote","errors":1,"invocations":1000}` {
		t.Fatalf("VALIDATE_STAGE result = %s", got)
	}
}

func TestMoveAliasChecksTheCodeHashOfTheVersion(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	fn, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fnName), Qualifier: aws.String(e.green)})
	if err != nil {
		t.Fatal(err)
	}
	m := e.forwardNoGate(100)
	m.CodeSha256 = "not-the-hash"
	if _, err := e.ctl.MoveAlias(t.Context(), m); !errors.Is(err, alias.ErrVersionMismatch) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount("UpdateAlias") != 0 {
		t.Fatal("nothing may be called")
	}
	m.CodeSha256 = aws.ToString(fn.Configuration.CodeSha256)
	if _, err := e.ctl.MoveAlias(t.Context(), m); err != nil {
		t.Fatal(err)
	}
}

// bluegreen parity of a healthy gradual deploy: every wait lasts what it must
// (in one-minute slices, with an alias healthcheck in each), every stage checks
// the new version directly, and the service validation pings the alias three times.
func TestHealthyGradualRolloutWaitsAndChecksLikeBlueGreen(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 1000)
	e.cw.set(e.green, 1, 1000)
	b, _ := e.ctl.Baseline(t.Context(), e.params(true))
	if _, err := e.ctl.Rollout(t.Context(), e.params(true), b); err != nil {
		t.Fatal(err)
	}
	c := cfg()
	var total time.Duration
	for _, d := range e.clock.Sleeps {
		if d > time.Minute {
			t.Fatalf("a sleep of %s: the wait must go in one-minute slices", d)
		}
		total += d
	}
	stages := len(c.Steps) // 10, 50 and the 100% bake
	want := time.Duration(stages-1)*c.Interval + c.Bake
	if total != want || len(e.clock.Sleeps) != 9 {
		t.Fatalf("slept %s in %d slices, want %s in 9", total, len(e.clock.Sleeps), want)
	}
	// PREFLIGHT + one direct check per stage.
	if n := e.invokedWith(e.green); n != 1+stages {
		t.Fatalf("direct checks of green = %d, want %d", n, 1+stages)
	}
	// Per stage: 1 + 1 right away + 2 (minutes 1 and 2); plus 3 of VALIDATE_SERVICE.
	if n := e.invokedWith(live); n != stages*4+3 {
		t.Fatalf("alias checks = %d, want %d", n, stages*4+3)
	}
}

func TestNewAliasFinalCheckPingsTheAliasThreeTimes(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	b, _ := e.ctl.Baseline(t.Context(), e.params(true))
	if _, err := e.ctl.Rollout(t.Context(), e.params(true), b); err != nil {
		t.Fatal(err)
	}
	if n := e.invokedWith(live); n != 3 {
		t.Fatalf("alias pings = %d, want 3", n)
	}
}

// A service without healthcheck and with traffic: no PREFLIGHT, no gate, and the
// service validation is recorded as skipped.
func TestRolloutWithoutHealthcheckUsesNoGateAndRecordsSkipped(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 1000)
	e.cw.set(e.green, 1, 1000)
	p := e.params(false)
	b, err := e.ctl.Baseline(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.Rollout(t.Context(), p, b); err != nil {
		t.Fatal(err)
	}
	steps := e.steps()
	if steps[0].Kind != model.StepUpdateAlias || steps[len(steps)-1].Result != `{"healthcheck":"skipped"}` {
		t.Fatalf("steps = %s", kinds(steps))
	}
	if len(e.lam.Invocations(fnName)) != 0 {
		t.Fatal("no healthcheck configured: nothing may be invoked")
	}
}

// A throttled Invoke before the wait is repeated by the engine; one during the
// wait is a failed healthcheck (repeating the call would repeat the wait).
func TestThrottledHealthcheckIsRetriedBeforeTheWaitAndFailsDuring(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	th := &nthThrottle{inner: e.lam, n: 1}
	if err := e.controller(th).Preflight(t.Context(), e.params(true), alias.Baseline{}); err != nil {
		t.Fatal(err)
	}
	if th.calls != 2 {
		t.Fatalf("invokes = %d, want the throttled one and its retry", th.calls)
	}
	if len(e.clock.Sleeps) != 1 {
		t.Fatalf("sleeps = %v: the retry waits with backoff", e.clock.Sleeps)
	}

	e2 := newEnv(t, false)
	e2.cw.set(e2.green, 0, 1000)
	th2 := &nthThrottle{inner: e2.lam, n: 3} // alias, green, then the first check of the wait
	b := alias.Baseline{BlueVersion: e2.blue, Traffic: telemetry.TrafficWithTraffic}
	err := e2.controller(th2).ValidateStage(t.Context(), e2.params(true), b, 3*time.Minute)
	if !errors.Is(err, alias.ErrHealthcheck) || th2.calls != 3 {
		t.Fatalf("err = %v after %d invokes", err, th2.calls)
	}
	if got := kinds(e2.steps()); got != "VALIDATE_STAGE:FAILED" {
		t.Fatalf("steps = %s", got)
	}
}

type noLedger struct{}

func (noLedger) ListSteps(context.Context, string, string) ([]model.Step, error) { return nil, nil }

// Rollout never moves the alias on its own word: the gate reads the ledger.
func TestRolloutDoesNotMoveTheAliasWithoutTheLedgerProof(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 1000)
	c, err := alias.New(alias.Config{Engine: e.eng, Steps: noLedger{}, PK: pk, OpID: opID, Lambda: e.lam, Invoker: e.lam, Metrics: e.cw, Clock: e.clock})
	if err != nil {
		t.Fatal(err)
	}
	b := alias.Baseline{BlueVersion: e.blue, Traffic: telemetry.TrafficWithTraffic}
	if _, err := c.Rollout(t.Context(), e.params(true), b); !errors.Is(err, alias.ErrNotCleared) {
		t.Fatalf("err = %v, want ErrNotCleared", err)
	}
	if e.lam.CallCount("UpdateAlias") != 0 {
		t.Fatal("the alias must not move")
	}
}
