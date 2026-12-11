package alias_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"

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
	// The three pings of VALIDATE_SERVICE are one second apart: two more sleeps of 1s.
	want := time.Duration(stages-1)*c.Interval + c.Bake + 2*time.Second
	if total != want || len(e.clock.Sleeps) != 11 {
		t.Fatalf("slept %s in %d slices, want %s in 11", total, len(e.clock.Sleeps), want)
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

// A throttled Invoke before the wait is repeated by the engine (step.attempts=2);
// one during the wait is retried in place, a bounded number of times, and only
// then is it a failed healthcheck.
func TestThrottledHealthcheckIsRetriedByTheEngineBeforeTheWait(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	th := &nthThrottle{inner: e.lam, n: 1}
	if err := e.controller(th).Preflight(t.Context(), e.params(true), alias.Baseline{}); err != nil {
		t.Fatal(err)
	}
	if th.calls != 2 || len(e.clock.Sleeps) != 1 {
		t.Fatalf("invokes = %d sleeps = %v: the throttled one and the engine's retry", th.calls, e.clock.Sleeps)
	}
	// The alias check that opens a stage is before the wait: the ENGINE repeats it.
	e2 := newEnv(t, false)
	e2.cw.set(e2.green, 0, 1000)
	rec, ctx := telemetrytest.NewRecorder(t)
	th2 := &nthThrottle{inner: e2.lam, n: 1}
	b := alias.Baseline{BlueVersion: e2.blue, Traffic: telemetry.TrafficWithTraffic}
	if err := e2.controller(th2).ValidateStage(ctx, e2.params(true), b, time.Minute); err != nil {
		t.Fatal(err)
	}
	rec.One(t, telemetry.SpanStep).RequireAttr(t, "step.attempts", 2)
}

func TestThrottledHealthcheckDuringTheWaitIsRetriedInPlace(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.green, 0, 1000)
	rec, ctx := telemetrytest.NewRecorder(t)
	th := &nthThrottle{inner: e.lam, n: 3, upTo: 4} // alias, green, then two throttles in the wait
	b := alias.Baseline{BlueVersion: e.blue, Traffic: telemetry.TrafficWithTraffic}
	if err := e.controller(th).ValidateStage(ctx, e.params(true), b, time.Minute); err != nil {
		t.Fatalf("a transient 429 in the wait must not roll back a healthy deploy: %v", err)
	}
	rec.One(t, telemetry.SpanStep).RequireAttr(t, "step.attempts", 1) // the Call was not repeated
	// Two backoffs of the engine's policy, then the minute of the wait.
	if len(e.clock.Sleeps) != 3 || e.clock.Sleeps[2] != time.Minute {
		t.Fatalf("sleeps = %v", e.clock.Sleeps)
	}
}

func TestThrottledHealthcheckDuringTheWaitFailsWhenAttemptsRunOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.green, 0, 1000)
	th := &nthThrottle{inner: e.lam, n: 3, upTo: 100}
	b := alias.Baseline{BlueVersion: e.blue, Traffic: telemetry.TrafficWithTraffic}
	err := e.controller(th).ValidateStage(t.Context(), e.params(true), b, 3*time.Minute)
	// alias, green, then the attempts of the bounded loop: at most 12, fewer when the waits (backoff with jitter) reach
	// the one-minute budget first.
	if !errors.Is(err, alias.ErrHealthcheck) || th.calls < 2+9 || th.calls > 2+12 {
		t.Fatalf("err = %v after %d invokes", err, th.calls)
	}
	var waited time.Duration
	for _, d := range e.clock.Sleeps {
		waited += d
	}
	if waited > time.Minute {
		t.Fatalf("waited %s in the retries, want at most 1m", waited)
	}
	if got := kinds(e.steps()); got != "VALIDATE_STAGE:FAILED" {
		t.Fatalf("steps = %s", got)
	}
}

// A function with two versions and a live alias, to put foreign moves in the ledger.
func (e *env) otherFunction(name string) (v1, v2 string) {
	e.t.Helper()
	if _, err := e.lam.CreateFunction(e.t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(name), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123456789012:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Code: &lambdatypes.FunctionCode{ZipFile: []byte("o1")},
	}); err != nil {
		e.t.Fatal(err)
	}
	pub := func(code string) string {
		if _, err := e.lam.UpdateFunctionCode(e.t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(name), ZipFile: []byte(code)}); err != nil {
			e.t.Fatal(err)
		}
		out, err := e.lam.PublishVersion(e.t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(name)})
		if err != nil {
			e.t.Fatal(err)
		}
		return aws.ToString(out.Version)
	}
	v1, v2 = pub("o2"), pub("o3")
	if _, err := e.lam.CreateAlias(e.t.Context(), &lambda.CreateAliasInput{FunctionName: aws.String(name), Name: aws.String(live), FunctionVersion: aws.String(v1)}); err != nil {
		e.t.Fatal(err)
	}
	return v1, v2
}

// The public MoveAlias never does a rollback, whatever the percentage or blue.
func TestPublicMoveAliasRejectsRollbackEntirely(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	third := e.publish()
	for _, m := range []alias.Move{
		{Version: e.green, From: e.blue, GreenPercent: 100, Rollback: true},
		{Version: e.green, Blue: third, From: e.blue, GreenPercent: 50, Rollback: true},
		{Version: e.green, From: e.blue, GreenPercent: 100, Rollback: true, NoHealthcheck: true},
	} {
		m.Function, m.Alias = fnName, live
		if _, err := e.ctl.MoveAlias(t.Context(), m); !errors.Is(err, alias.ErrInvalidMove) {
			t.Fatalf("%+v: err = %v", m, err)
		}
	}
	if e.lam.CallCount("UpdateAlias") != 0 || len(e.steps()) != 0 {
		t.Fatal("a refused move must write nothing")
	}
}

// With no Baseline, RollbackAlias restores the origin of the confirmed move in the ledger.
func TestRollbackAliasWithoutBaselineUsesTheLedgerOrigin(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	if _, err := e.ctl.MoveAlias(t.Context(), e.forwardNoGate(10)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.RollbackAlias(t.Context(), e.params(true), alias.Baseline{}); err != nil {
		t.Fatal(err)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v", v, w)
	}
}

// The ledger origin is only trusted for the same version, function and alias.
func TestRollbackAliasLedgerOriginIgnoresOtherVersionsAliasesAndFunctions(t *testing.T) {
	t.Parallel()
	newLedger := func() *env { return newEnv(t, false) }
	rollbackRefused := func(e *env, what string) {
		t.Helper()
		before := e.lam.CallCount("UpdateAlias")
		if _, err := e.ctl.RollbackAlias(t.Context(), e.params(true), alias.Baseline{}); !errors.Is(err, alias.ErrInvalidMove) {
			t.Fatalf("%s: err = %v, want ErrInvalidMove", what, err)
		}
		if e.lam.CallCount("UpdateAlias") != before {
			t.Fatalf("%s: the alias must not move", what)
		}
	}

	// A confirmed move to ANOTHER version (third), not to p.Version (green).
	e := newLedger()
	third := e.publish()
	if _, err := e.ctl.MoveAlias(t.Context(), alias.Move{Function: fnName, Alias: live, Version: third, From: e.blue, GreenPercent: 100, NoHealthcheck: true}); err != nil {
		t.Fatal(err)
	}
	rollbackRefused(e, "other version")

	// A move to green on ANOTHER alias of the same function, from a third version.
	e = newLedger()
	third = e.publish()
	if _, err := e.lam.CreateAlias(t.Context(), &lambda.CreateAliasInput{FunctionName: aws.String(fnName), Name: aws.String("beta"), FunctionVersion: aws.String(third)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.MoveAlias(t.Context(), alias.Move{Function: fnName, Alias: "beta", Version: e.green, From: third, GreenPercent: 100, NoHealthcheck: true}); err != nil {
		t.Fatal(err)
	}
	rollbackRefused(e, "other alias")

	// A move on ANOTHER function whose target happens to be the same version number.
	e = newLedger()
	v1, v2 := e.otherFunction("other-fn")
	if v2 != e.green { // the fixture numbers must collide for this to prove something
		t.Skipf("version numbers do not collide: %s vs %s", v2, e.green)
	}
	if _, err := e.ctl.MoveAlias(t.Context(), alias.Move{Function: "other-fn", Alias: live, Version: v2, From: v1, GreenPercent: 100, NoHealthcheck: true}); err != nil {
		t.Fatal(err)
	}
	rollbackRefused(e, "other function")
}

// From must be a version the alias serves now, even when the alias already is at
// the destination (such a move used to be CONFIRMED and then authorize a rollback).
func TestMoveAliasRejectsAFromThatTheAliasDoesNotServe(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	third := e.publish()
	// Alias at blue: From=third is not live.
	m := alias.Move{Function: fnName, Alias: live, Version: e.green, From: third, GreenPercent: 100, NoHealthcheck: true}
	if _, err := e.ctl.MoveAlias(t.Context(), m); !errors.Is(err, alias.ErrAliasDrift) {
		t.Fatalf("err = %v", err)
	}
	// Alias already at green: From=third is still not live.
	if _, err := e.ctl.MoveAlias(t.Context(), e.forwardNoGate(100)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.MoveAlias(t.Context(), m); !errors.Is(err, alias.ErrAliasDrift) {
		t.Fatalf("alias already at the target: err = %v", err)
	}
	if got := kinds(e.steps()); got != "UPDATE_ALIAS:CONFIRMED" {
		t.Fatalf("steps = %s", got)
	}
}

func TestDirectStrategyWithAnExistingAliasEndsWithServiceValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	p := e.params(true)
	p.Strategy = deployer.RolloutStrategyDirect
	b, err := e.ctl.Baseline(t.Context(), p)
	if err != nil || b.BlueVersion != e.blue || b.Traffic != telemetry.TrafficLow {
		t.Fatalf("baseline %+v %v", b, err)
	}
	out, err := e.ctl.Rollout(t.Context(), p, b)
	if err != nil || out.Strategy != string(deployer.RolloutStrategyDirect) || out.FinalPercent != 100 {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if got := kinds(e.steps()); got != "PREFLIGHT:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_SERVICE:CONFIRMED" {
		t.Fatalf("steps = %s", got)
	}
	if n := e.invokedWith(live); n != 3 {
		t.Fatalf("alias pings = %d", n)
	}
	// And it rolls back when the service validation fails.
	e2 := newEnv(t, false)
	b2, _ := e2.ctl.Baseline(t.Context(), p2(e2))
	e2.failing(live)
	out2, err := e2.ctl.Rollout(t.Context(), p2(e2), b2)
	if !errors.Is(err, alias.ErrHealthcheck) || !out2.RolledBack {
		t.Fatalf("out=%+v err=%v", out2, err)
	}
	if v, _ := e2.aliasState(); v != e2.blue {
		t.Fatalf("alias = %s, want blue", v)
	}
}

func p2(e *env) alias.Params {
	p := e.params(true)
	p.Strategy = deployer.RolloutStrategyDirect
	return p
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
