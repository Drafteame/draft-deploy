package alias_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// A version that answers 500 is rolled back by itself, with little traffic
// (healthcheck only) and with traffic (healthcheck plus error rate).

// The healthcheck of the version itself (direct, before any traffic) catches the
// 500: the alias never moved.
func TestVersionReturning500RollsBackOnItsOwnLowTraffic(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 10) // under 50 invocations: low traffic
	b, err := e.ctl.Baseline(t.Context(), e.params(true))
	if err != nil || b.Traffic != telemetry.TrafficLow {
		t.Fatalf("baseline: %+v %v", b, err)
	}
	e.returns500(e.green)
	p := e.params(true)
	p.Health.RequireHTTPStatus = true
	out, err := e.ctl.Rollout(t.Context(), p, b)
	if !errors.Is(err, alias.ErrHealthcheck) {
		t.Fatalf("err = %v, want ErrHealthcheck", err)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v, want blue 100%%", v, w)
	}
	if got := kinds(e.steps()); got != "PREFLIGHT:FAILED" {
		t.Fatalf("steps = %s", got)
	}
	if out.RolledBack {
		t.Fatal("nothing moved, nothing to roll back")
	}
}

// The version passes its direct check but fails once it receives traffic through
// the alias: the alias goes back to blue and the service is validated.
func TestVersionReturning500AfterTrafficShiftRollsBackLowTraffic(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 10)
	b, err := e.ctl.Baseline(t.Context(), e.params(true))
	if err != nil {
		t.Fatal(err)
	}
	e.lam.SetInvokeHandler(fnName, "", func(string, []byte) (fakesResult, error) { // direct checks of a version
		return fakesResult{Payload: []byte(`{"statusCode":200}`)}, nil
	})
	e.lam.SetInvokeHandler(fnName, live, func(ver string, _ []byte) (fakesResult, error) {
		if ver == e.green {
			return fakesResult{Payload: []byte(`{"statusCode":500}`)}, nil
		}
		return fakesResult{Payload: []byte(`{"statusCode":200}`)}, nil
	})
	p := e.params(true)
	p.Health.RequireHTTPStatus = true
	out, err := e.ctl.Rollout(t.Context(), p, b)
	if !errors.Is(err, alias.ErrHealthcheck) {
		t.Fatalf("err = %v, want ErrHealthcheck", err)
	}
	if !out.RolledBack || out.RollbackReason == "" {
		t.Fatalf("outcome = %+v", out)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v, want blue 100%%", v, w)
	}
	want := "PREFLIGHT:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_STAGE:FAILED UPDATE_ALIAS:CONFIRMED VALIDATE_SERVICE:CONFIRMED"
	if got := kinds(e.steps()); got != want {
		t.Fatalf("steps = %s\nwant    %s", got, want)
	}
}

func TestVersionReturning500RollsBackOnItsOwnWithTraffic(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 1, 1000)
	e.cw.set(e.green, 100, 1000) // 10% errors
	b, err := e.ctl.Baseline(t.Context(), e.params(true))
	if err != nil || b.Traffic != telemetry.TrafficWithTraffic {
		t.Fatalf("baseline: %+v %v", b, err)
	}
	out, err := e.ctl.Rollout(t.Context(), e.params(true), b)
	if !errors.Is(err, alias.ErrValidation) {
		t.Fatalf("err = %v, want ErrValidation", err)
	}
	if !out.RolledBack {
		t.Fatalf("outcome = %+v", out)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v, want blue 100%%", v, w)
	}
	last := e.steps()
	if kinds(last) != "PREFLIGHT:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_STAGE:FAILED UPDATE_ALIAS:CONFIRMED VALIDATE_SERVICE:CONFIRMED" {
		t.Fatalf("steps = %s", kinds(last))
	}
}

func TestVersionWithHealthyTrafficIsPromotedToAllTraffic(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 1, 1000)
	e.cw.set(e.green, 7, 1000) // 0.7% <= 0.75%
	b, _ := e.ctl.Baseline(t.Context(), e.params(true))
	out, err := e.ctl.Rollout(t.Context(), e.params(true), b)
	if err != nil || out.RolledBack || out.FinalPercent != 100 {
		t.Fatalf("out = %+v err = %v", out, err)
	}
	if v, w := e.aliasState(); v != e.green || len(w) != 0 {
		t.Fatalf("alias = %s %v, want green 100%%", v, w)
	}
	want := "PREFLIGHT:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_STAGE:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_STAGE:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_STAGE:CONFIRMED VALIDATE_SERVICE:CONFIRMED"
	if got := kinds(e.steps()); got != want {
		t.Fatalf("steps = %s\nwant    %s", got, want)
	}
}

// The threshold is the one of bluegreen.go (0.75%): exactly on it passes, above
// it rolls back. The percentages and the minimum come from the same config.
func TestErrorRateThresholdComesFromBlueGreen(t *testing.T) {
	t.Parallel()
	c := deployer.DefaultRolloutConfig()
	if c.ErrorRateThreshold != 0.0075 || c.MinInvocations != 50 {
		t.Fatalf("bluegreen defaults changed: %+v", c)
	}
	for _, tc := range []struct {
		errs     float64
		rollback bool
	}{{75, false}, {76, true}} {
		e := newEnv(t, false)
		e.cw.set(e.blue, 0, 10000)
		e.cw.set(e.green, tc.errs, 10000)
		b, _ := e.ctl.Baseline(t.Context(), e.params(true))
		out, err := e.ctl.Rollout(t.Context(), e.params(true), b)
		if tc.rollback != (err != nil) || out.RolledBack != tc.rollback {
			t.Fatalf("errors=%v: out=%+v err=%v", tc.errs, out, err)
		}
	}
}

func TestCloudWatchFailureReadingBaselineFailsBeforePublishing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.fail = errors.New("cloudwatch down")
	_, err := e.ctl.Baseline(t.Context(), e.params(true))
	if !errors.Is(err, alias.ErrBaselineUnavailable) {
		t.Fatalf("err = %v, want ErrBaselineUnavailable", err)
	}
	if n := len(e.steps()); n != 0 {
		t.Fatalf("%d steps written, want none", n)
	}
	if e.lam.CallCount("PublishVersion") != 2 { // the two of the fixture, none new
		t.Fatal("nothing may be published")
	}
}

func TestCloudWatchFailureMidDeployWithTrafficRollsBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 1, 1000)
	e.cw.set(e.green, 0, 1000)
	b, err := e.ctl.Baseline(t.Context(), e.params(true))
	if err != nil {
		t.Fatal(err)
	}
	e.cw.fail = errors.New("cloudwatch went away") // after the baseline
	out, err := e.ctl.Rollout(t.Context(), e.params(true), b)
	if !errors.Is(err, alias.ErrValidation) || !out.RolledBack {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v, want blue", v, w)
	}
}

func TestLowTrafficWithoutHealthcheckIsRejectedBeforePublishing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 3, 10)
	_, err := e.ctl.Baseline(t.Context(), e.params(false))
	if !errors.Is(err, alias.ErrHealthcheckRequired) {
		t.Fatalf("err = %v, want ErrHealthcheckRequired", err)
	}
	// No datapoints at all is also low traffic.
	e2 := newEnv(t, false)
	if _, err := e2.ctl.Baseline(t.Context(), e2.params(false)); !errors.Is(err, alias.ErrHealthcheckRequired) {
		t.Fatalf("err = %v, want ErrHealthcheckRequired", err)
	}
}

func TestBaselineRefusesAnAliasWithSplitTraffic(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	if _, err := e.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{
		FunctionName: aws.String(fnName), Name: aws.String(live), FunctionVersion: aws.String(e.green),
		RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{e.blue: 0.5}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.Baseline(t.Context(), e.params(true)); !errors.Is(err, alias.ErrSplitTraffic) {
		t.Fatalf("err = %v, want ErrSplitTraffic", err)
	}
}

func TestNewAliasIsCreatedAfterHealthcheckAndNeverRolledBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	b, err := e.ctl.Baseline(t.Context(), e.params(true))
	if err != nil || b.BlueVersion != "" {
		t.Fatalf("baseline %+v %v", b, err)
	}
	out, err := e.ctl.Rollout(t.Context(), e.params(true), b)
	if err != nil || out.Strategy != string(deployer.RolloutStrategyDirect) {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if v, _ := e.aliasState(); v != e.green {
		t.Fatalf("alias = %s", v)
	}
	if got := kinds(e.steps()); got != "PREFLIGHT:CONFIRMED UPDATE_ALIAS:CONFIRMED VALIDATE_SERVICE:CONFIRMED" {
		t.Fatalf("steps = %s", got)
	}
}

// Moving the alias exposes traffic: it needs the desired version and a healthcheck
// that passed (PREFLIGHT CONFIRMED for that very version in the ledger).
func TestMoveAliasRequiresPassedHealthcheckForThatVersion(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	m := alias.Move{Function: fnName, Alias: live, Version: e.green, Blue: e.blue, From: e.blue, GreenPercent: 10}
	if _, err := e.ctl.MoveAlias(t.Context(), m); !errors.Is(err, alias.ErrNotCleared) {
		t.Fatalf("err = %v, want ErrNotCleared", err)
	}
	if e.lam.CallCount("UpdateAlias") != 0 || len(e.steps()) != 0 {
		t.Fatal("a refused move must write nothing and call nothing")
	}
	// A healthcheck of ANOTHER version does not clear this one.
	other := e.publish()
	if err := e.ctl.Preflight(t.Context(), alias.Params{Function: fnName, Alias: live, Version: other, Health: alias.Health{Enabled: true}}, alias.Baseline{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.MoveAlias(t.Context(), m); !errors.Is(err, alias.ErrNotCleared) {
		t.Fatalf("err = %v, want ErrNotCleared", err)
	}
	if err := e.ctl.Preflight(t.Context(), e.params(true), alias.Baseline{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.MoveAlias(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if v, w := e.aliasState(); v != e.green || w[e.blue] != 0.9 {
		t.Fatalf("alias = %s %v", v, w)
	}
}

func TestMoveAliasRefusesAVersionThatIsNotTheDesiredOne(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	for name, m := range map[string]alias.Move{
		"latest":      {Version: "$LATEST", GreenPercent: 100, From: e.blue},
		"missing":     {Version: "99", GreenPercent: 100, From: e.blue},
		"empty":       {Version: "", GreenPercent: 100, From: e.blue},
		"split blue":  {Version: e.green, GreenPercent: 10, From: e.blue},
		"same blue":   {Version: e.green, Blue: e.green, GreenPercent: 10, From: e.blue},
		"bad percent": {Version: e.green, Blue: e.blue, GreenPercent: 0, From: e.blue},
	} {
		m.Function, m.Alias, m.NoHealthcheck = fnName, live, true // the version checks come first
		if _, err := e.ctl.MoveAlias(t.Context(), m); !errors.Is(err, alias.ErrInvalidMove) && !errors.Is(err, alias.ErrVersionMismatch) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if e.lam.CallCount("UpdateAlias") != 0 || len(e.steps()) != 0 {
		t.Fatal("a refused move must write nothing and call nothing")
	}
}

func TestMoveAliasRefusesWhenTheAliasPointsElsewhere(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	third := e.publish() // someone else moved the alias to a third version
	if _, err := e.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(fnName), Name: aws.String(live), FunctionVersion: aws.String(third)}); err != nil {
		t.Fatal(err)
	}
	_, err := e.ctl.MoveAlias(t.Context(), alias.Move{Function: fnName, Alias: live, Version: e.green, From: e.blue, GreenPercent: 100, NoHealthcheck: true})
	if !errors.Is(err, alias.ErrAliasDrift) {
		t.Fatalf("err = %v, want ErrAliasDrift", err)
	}
	if v, _ := e.aliasState(); v != third {
		t.Fatalf("alias = %s: it must not be touched", v)
	}
}

// The response of UpdateAlias is lost: the engine reads the alias (Spec.Verify)
// and closes the step CONFIRMED without moving it twice.
func TestMoveAliasLostResponseIsResolvedByReadingTheAlias(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.lam.LoseResponse("UpdateAlias", 1)
	res, err := e.ctl.MoveAlias(t.Context(), alias.Move{Function: fnName, Alias: live, Version: e.green, From: e.blue, GreenPercent: 100, NoHealthcheck: true})
	if err != nil || res.Status != model.StepConfirmed || !res.AlreadyApplied {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if n := e.lam.CallCount("UpdateAlias"); n != 1 {
		t.Fatalf("UpdateAlias called %d times, want 1", n)
	}
}

// A move that was NOT applied (rejected after the intent) ends FAILED, never
// CONFIRMED blind.
func TestMoveAliasRejectedStepIsFailed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.lam.RejectNext("UpdateAlias", &lambdatypes.InvalidParameterValueException{Message: aws.String("nope")})
	_, err := e.ctl.MoveAlias(t.Context(), alias.Move{Function: fnName, Alias: live, Version: e.green, From: e.blue, GreenPercent: 100, NoHealthcheck: true})
	var sf *engine.StepFailedError
	if !errors.As(err, &sf) {
		t.Fatalf("err = %v, want StepFailedError", err)
	}
	if v, _ := e.aliasState(); v != e.blue {
		t.Fatalf("alias = %s, want blue", v)
	}
}

// Only the rollback move may start after a FAILED step.
func TestOnlyRollbackMoveStartsAfterAFailedStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.failing(e.green)
	if err := e.ctl.Preflight(t.Context(), e.params(true), alias.Baseline{}); !errors.Is(err, alias.ErrHealthcheck) {
		t.Fatalf("err = %v", err)
	}
	forward := alias.Move{Function: fnName, Alias: live, Version: e.green, Blue: e.blue, From: e.blue, GreenPercent: 10, NoHealthcheck: true}
	if _, err := e.ctl.MoveAlias(t.Context(), forward); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("a forward move after FAILED: err = %v", err)
	}
	if _, err := e.ctl.RollbackAlias(t.Context(), e.params(true), alias.Baseline{BlueVersion: e.blue}); err != nil {
		t.Fatalf("rollback move: %v", err)
	}
}

// The caller does not decide what a rollback is: MoveAlias accepts Rollback only
// for a version the ledger shows the alias moved away from; RollbackAlias only
// for the Baseline's blue version. A forward move without the gate is refused
// unless the service has no healthcheck (NoHealthcheck).
func TestRollbackAndGateFlagsAreValidatedByTheController(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.failing(e.green)
	if err := e.ctl.Preflight(t.Context(), e.params(true), alias.Baseline{}); err == nil {
		t.Fatal("want a failed preflight")
	}
	bad := alias.Move{Function: fnName, Alias: live, Version: e.green, From: e.blue, GreenPercent: 100, Rollback: true}
	if _, err := e.ctl.MoveAlias(t.Context(), bad); !errors.Is(err, alias.ErrInvalidMove) {
		t.Fatalf("rollback to an unproven version: err = %v", err)
	}
	if _, err := e.ctl.RollbackAlias(t.Context(), e.params(true), alias.Baseline{BlueVersion: e.green}); !errors.Is(err, alias.ErrInvalidMove) {
		t.Fatalf("rollback to the new version: err = %v", err)
	}
	if _, err := e.ctl.RollbackAlias(t.Context(), e.params(true), alias.Baseline{}); !errors.Is(err, alias.ErrInvalidMove) {
		t.Fatalf("rollback without a previous version: err = %v", err)
	}
	both := alias.Move{Function: fnName, Alias: live, Version: e.blue, From: e.green, GreenPercent: 100, Rollback: true, NoHealthcheck: true}
	if _, err := e.ctl.MoveAlias(t.Context(), both); !errors.Is(err, alias.ErrInvalidMove) {
		t.Fatalf("rollback with NoHealthcheck: err = %v", err)
	}
	gated := alias.Move{Function: fnName, Alias: live, Version: e.green, Blue: e.blue, From: e.blue, GreenPercent: 10}
	if _, err := e.ctl.MoveAlias(t.Context(), gated); !errors.Is(err, alias.ErrNotCleared) {
		t.Fatalf("forward without a passed healthcheck: err = %v", err)
	}
	if e.lam.CallCount("UpdateAlias") != 0 || len(e.steps()) != 1 { // only the failed PREFLIGHT
		t.Fatalf("a refused move must write nothing: %s", kinds(e.steps()))
	}
}

// After a confirmed move away from blue, the ledger authorizes a Move.Rollback to blue.
func TestMoveAliasRollbackIsAcceptedWhenTheLedgerShowsTheOrigin(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	fwd := alias.Move{Function: fnName, Alias: live, Version: e.green, Blue: e.blue, From: e.blue, GreenPercent: 10, NoHealthcheck: true}
	if _, err := e.ctl.MoveAlias(t.Context(), fwd); err != nil {
		t.Fatal(err)
	}
	back := alias.Move{Function: fnName, Alias: live, Version: e.blue, From: e.green, GreenPercent: 100, Rollback: true}
	if _, err := e.ctl.MoveAlias(t.Context(), back); err != nil {
		t.Fatal(err)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v", v, w)
	}
}

func TestNewRejectsAnIncompleteConfig(t *testing.T) {
	t.Parallel()
	if _, err := alias.New(alias.Config{}); err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(alias.ErrNotCleared.Error(), "healthcheck") {
		t.Fatal("ErrNotCleared must say why")
	}
}
