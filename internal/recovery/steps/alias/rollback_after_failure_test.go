package alias_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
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

// moveToGreen moves the alias to 50% green through X6 (a CONFIRMED UPDATE_ALIAS).
func moveToGreen(t *testing.T, e *env) (alias.Params, alias.Baseline) {
	t.Helper()
	e.cw.set(e.blue, 0, 10)
	p := e.params(true)
	b, err := e.ctl.Baseline(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ctl.Preflight(t.Context(), p, b); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.MoveAlias(t.Context(), alias.Move{Function: fnName, Alias: live, Version: e.green, GreenPercent: 50, Blue: e.blue, From: e.blue}); err != nil {
		t.Fatal(err)
	}
	return p, b
}

// A step left INTENT (the context was canceled mid call) or UNKNOWN (an answer
// nobody can classify) is NOT rolled back: resume resolves it against AWS. Nothing is
// written and the alias stays where it is.
func TestRollbackAfterFailureLeavesIntentAndUnknownAlone(t *testing.T) {
	t.Parallel()
	for name, leave := range map[string]func(t *testing.T, e *env){
		"INTENT": func(t *testing.T, e *env) {
			ctx, cancel := context.WithCancel(t.Context())
			_, err := e.eng.Run(ctx, engine.Spec{Kind: model.StepValidateStage, Function: fnName, Desired: `{"x":1}`,
				Call: func(context.Context) (string, error) { cancel(); return "", ctx.Err() }})
			if err == nil {
				t.Fatal("the step must not close")
			}
		},
		"UNKNOWN": func(t *testing.T, e *env) {
			_, err := e.eng.Run(t.Context(), engine.Spec{Kind: model.StepValidateStage, Function: fnName, Desired: `{"x":1}`,
				Call: func(context.Context) (string, error) { return "", errors.New("connection reset by peer") }})
			if err == nil {
				t.Fatal("the step must not close")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, false)
			p, b := moveToGreen(t, e)
			leave(t, e)
			if last, _ := e.eng.Last(); string(last.Status) != name {
				t.Fatalf("last step is %s, want %s", last.Status, name)
			}
			before, vBefore := kinds(e.steps()), e.green
			cause := errors.New("cause")
			rb, err := e.ctl.RollbackAfterFailure(context.Background(), p, b, true, cause)
			if rb || err != cause || kinds(e.steps()) != before {
				t.Fatalf("rolledBack=%v err=%v steps=%s", rb, err, kinds(e.steps()))
			}
			if v, _ := e.aliasState(); v != vBefore {
				t.Fatalf("the alias moved to %s", v)
			}
		})
	}
}

// If RollbackAlias itself fails the alias was not restored: rolledBack is false and
// the error carries both causes.
func TestRollbackAfterFailureReportsNotRolledBackWhenTheMoveFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	p, b := moveToGreen(t, e)
	// A failed step, so the rollback is allowed, then the rollback move is refused.
	cause := e.failStep(t)
	e.lam.RejectNext("UpdateAlias", &lambdatypes.InvalidParameterValueException{Message: aws.String("no")})
	rb, err := e.ctl.RollbackAfterFailure(t.Context(), p, b, true, cause)
	if rb || !errors.Is(err, cause) || err == cause {
		t.Fatalf("rolledBack=%v err=%v", rb, err)
	}
}

// failStep closes a step FAILED through the engine and returns its error.
func (e *env) failStep(t *testing.T) error {
	t.Helper()
	_, err := e.eng.Run(t.Context(), engine.Spec{Kind: model.StepValidateStage, Function: fnName, Desired: `{"x":2}`,
		Call: func(context.Context) (string, error) {
			return "", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad")}
		}})
	if err == nil {
		t.Fatal("the step must fail")
	}
	return err
}

// A caller that resolved a pending move (CONFIRMED by a verify) restores through
// RestoreAfterResolvedMove: the guard on a FAILED last step does not apply.
func TestRestoreAfterResolvedMoveRestoresAfterAConfirmedMove(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	p, b := moveToGreen(t, e)
	if last, _ := e.eng.Last(); last.Status != model.StepConfirmed {
		t.Fatalf("last step is %s", last.Status)
	}
	cause := errors.New("cause")
	if rb, err := e.ctl.RollbackAfterFailure(t.Context(), p, b, true, cause); rb || err != cause {
		t.Fatalf("the guard must refuse a CONFIRMED last step: %v %v", rb, err)
	}
	rb, err := e.ctl.RestoreAfterResolvedMove(t.Context(), p, b, cause)
	if !rb || !errors.Is(err, cause) {
		t.Fatalf("rolledBack=%v err=%v", rb, err)
	}
	if v, w := e.aliasState(); v != e.blue || len(w) != 0 {
		t.Fatalf("alias = %s %v", v, w)
	}
}

// After a restore the validation is lenient (owner decision): the OLD version may not support the ping, so a non-2xx HTTP
// status is "unverifiable" (CONFIRMED, not a passed healthcheck) and the restore stands; a crash still fails.
func TestRestoreValidationIsLenientAboutTheHTTPStatusOfTheOldVersion(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		setup    func(e *env)
		wantErr  bool
		wantPart string
	}{
		"404 of the restored version":     {setup: func(e *env) { e.returnsStatus(404) }, wantPart: `"unverifiable"`},
		"a crash of the restored version": {setup: func(e *env) { e.failing(e.blue) }, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, false)
			p, b := moveToGreen(t, e)
			p.Health.RequireHTTPStatus = true
			tc.setup(e)
			cause := errors.New("the stage failed")
			rb, err := e.ctl.RestoreAfterResolvedMove(t.Context(), p, b, cause)
			if !rb {
				t.Fatalf("the alias was not restored: %v", err)
			}
			if tc.wantErr != (!errors.Is(err, nil) && err != cause) {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			rows := e.steps()
			last := rows[len(rows)-1]
			if last.Kind != model.StepValidateService {
				t.Fatalf("last step = %+v", last)
			}
			if !tc.wantErr && (last.Status != model.StepConfirmed || !strings.Contains(last.Result, tc.wantPart)) {
				t.Fatalf("last step = %+v, want CONFIRMED %s", last, tc.wantPart)
			}
		})
	}
}
