package alias_test

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// RollbackAfterFailure is the rollback of Rollout, callable by a caller that drives
// the steps one by one: after a FAILED stage validation it restores blue and
// validates the service; nothing moved, or a step that is not FAILED, returns the
// cause untouched and calls nothing.
func TestRollbackAfterFailureRestoresBlueAfterAFailedStage(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.blue, 0, 10)
	p := e.params(true)
	b, err := e.ctl.Baseline(t.Context(), p)
	if err != nil || b.Traffic != telemetry.TrafficLow {
		t.Fatalf("baseline %+v %v", b, err)
	}
	if err := e.ctl.Preflight(t.Context(), p, b); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.MoveAlias(t.Context(), alias.Move{Function: fnName, Alias: live, Version: e.green, GreenPercent: 10, Blue: e.blue, From: e.blue}); err != nil {
		t.Fatal(err)
	}
	e.failing(e.green)
	e.lam.SetRoller(func() float64 { return 0 })
	cause := e.ctl.ValidateStage(t.Context(), p, b, 0)
	if cause == nil {
		cause = errors.New("stage validation did not fail")
		t.Fatal(cause)
	}
	before := kinds(e.steps())

	// Not attempted: nothing is touched.
	if rb, err := e.ctl.RollbackAfterFailure(t.Context(), p, b, false, cause); rb || err != cause || kinds(e.steps()) != before {
		t.Fatalf("not attempted: rolledBack=%v err=%v steps=%s", rb, err, kinds(e.steps()))
	}
	rb, err := e.ctl.RollbackAfterFailure(t.Context(), p, b, true, cause)
	if !rb || !errors.Is(err, cause) {
		t.Fatalf("rolledBack=%v err=%v", rb, err)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v, want blue 100%%", v, w)
	}
	want := before + " UPDATE_ALIAS:CONFIRMED VALIDATE_SERVICE:CONFIRMED"
	if got := kinds(e.steps()); got != want {
		t.Fatalf("steps = %s\nwant    %s", got, want)
	}
}

// With the ledger empty there is no step to blame: nothing is rolled back.
func TestRollbackAfterFailureWithNoStepsDoesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	cause := errors.New("boom")
	if rb, err := e.ctl.RollbackAfterFailure(t.Context(), e.params(true), alias.Baseline{BlueVersion: e.blue}, true, cause); rb || err != cause {
		t.Fatalf("rolledBack=%v err=%v", rb, err)
	}
}
