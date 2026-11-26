package engine_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// kindSpec is a step of kind k that succeeds (ok) or ends FAILED (a definite rejection).
func kindSpec(k model.StepKind, ok bool) engine.Spec {
	return engine.Spec{Kind: k, Function: fnName, Desired: `{"k":"` + string(k) + `"}`, Call: func(context.Context) (string, error) {
		if ok {
			return "{}", nil
		}
		return "", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad")}
	}}
}

// resumeEngine is the engine a resume builds: it reads the ledger as the dead process left it.
func (e *env) resumeEngine(resume bool) *engine.Engine {
	e.t.Helper()
	en, err := engine.New(e.t.Context(), engine.Config{PK: pk, OpID: opID, ExecutionID: "exec-b", Lease: e.lease, Steps: e.store, Clock: e.clock, Resume: resume})
	if err != nil {
		e.t.Fatal(err)
	}
	return en
}

// failedLedger leaves a ledger that ends at a FAILED step of kind k, written by the first process.
func failedLedger(t *testing.T, k model.StepKind) *env {
	t.Helper()
	e := newEnv(t, nil)
	if _, err := e.engine().Run(t.Context(), kindSpec(k, false)); err == nil {
		t.Fatal("setup: the step must end FAILED")
	}
	return e
}

var noEffectKinds = []model.StepKind{model.StepPreflight, model.StepValidateStage, model.StepValidateService}

// The first step of a resume, of the same kind as the FAILED step before it, runs again with no Spec.AfterFailed.
func TestAllowAfterFailedRetriesTheSameNoEffectKindOnResume(t *testing.T) {
	for _, k := range noEffectKinds {
		t.Run(string(k), func(t *testing.T) {
			e := failedLedger(t, k)
			en := e.resumeEngine(true)
			if _, err := en.Run(t.Context(), kindSpec(k, true)); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
				t.Fatalf("without the permission the gate must block: %v", err)
			}
			if _, err := en.Run(engine.AllowAfterFailed(t.Context()), kindSpec(k, true)); err != nil {
				t.Fatalf("the retry of the same kind: %v", err)
			}
			if st := e.steps(); len(st) != 2 || st[0].Status != model.StepFailed || st[1].Status != model.StepConfirmed {
				t.Fatalf("ledger = %+v", st)
			}
		})
	}
}

// Another kind with the permission is refused, and nothing is written.
func TestAllowAfterFailedRefusesAnotherKind(t *testing.T) {
	e := failedLedger(t, model.StepPreflight)
	en := e.resumeEngine(true)
	if _, err := en.Run(engine.AllowAfterFailed(t.Context()), kindSpec(model.StepValidateService, true)); !errors.Is(err, engine.ErrInvalidSpec) {
		t.Fatalf("err = %v, want ErrInvalidSpec", err)
	}
	if n := len(e.steps()); n != 1 {
		t.Fatalf("the refused step wrote a row: %d rows", n)
	}
}

// A kind with effect never gets the permission, even behind a FAILED step of its own kind.
func TestAllowAfterFailedRefusesKindsWithEffect(t *testing.T) {
	for _, k := range []model.StepKind{model.StepUpdateAlias, model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion, model.StepEnsureIAM} {
		t.Run(string(k), func(t *testing.T) {
			e := failedLedger(t, k)
			en := e.resumeEngine(true)
			if _, err := en.Run(engine.AllowAfterFailed(t.Context()), kindSpec(k, true)); !errors.Is(err, engine.ErrInvalidSpec) {
				t.Fatalf("err = %v, want ErrInvalidSpec", err)
			}
			if n := len(e.steps()); n != 1 {
				t.Fatalf("the refused step wrote a row: %d rows", n)
			}
		})
	}
}

// The permission is spent by the first Run: a second step with the same context meets the ordinary gate.
func TestAllowAfterFailedIsSpentByTheFirstRun(t *testing.T) {
	e := failedLedger(t, model.StepValidateService)
	en := e.resumeEngine(true)
	ctx := engine.AllowAfterFailed(t.Context())
	if _, err := en.Run(ctx, kindSpec(model.StepValidateService, false)); err == nil {
		t.Fatal("setup: the retry must end FAILED again")
	}
	if _, err := en.Run(ctx, kindSpec(model.StepValidateService, true)); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("the second step with the same context: %v, want the gate", err)
	}
	// And a context whose permission was spent in a Run that was refused is spent too.
	e2 := failedLedger(t, model.StepPreflight)
	en2 := e2.resumeEngine(true)
	ctx2 := engine.AllowAfterFailed(t.Context())
	_, _ = en2.Run(ctx2, kindSpec(model.StepValidateStage, true)) // refused: another kind
	if _, err := en2.Run(ctx2, kindSpec(model.StepPreflight, true)); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("a refused Run must spend the permission: %v", err)
	}
}

// Only an engine of a resumed operation honors it.
func TestAllowAfterFailedIsRefusedOutsideResume(t *testing.T) {
	e := failedLedger(t, model.StepValidateService)
	en := e.resumeEngine(false)
	if _, err := en.Run(engine.AllowAfterFailed(t.Context()), kindSpec(model.StepValidateService, true)); !errors.Is(err, engine.ErrInvalidSpec) {
		t.Fatalf("err = %v, want ErrInvalidSpec", err)
	}
	if n := len(e.steps()); n != 1 {
		t.Fatalf("the refused step wrote a row: %d rows", n)
	}
}

// Only the first step the engine runs: after another step ran, the permission is refused.
func TestAllowAfterFailedIsOnlyForTheFirstStep(t *testing.T) {
	e := failedLedger(t, model.StepValidateService)
	en := e.resumeEngine(true)
	if _, err := en.Run(engine.AllowAfterFailed(t.Context()), kindSpec(model.StepValidateService, false)); err == nil {
		t.Fatal("setup: must end FAILED")
	}
	if _, err := en.Run(engine.AllowAfterFailed(t.Context()), kindSpec(model.StepValidateService, true)); !errors.Is(err, engine.ErrInvalidSpec) {
		t.Fatalf("a second step with a new permission: %v, want ErrInvalidSpec", err)
	}
}

// INTENT and UNKNOWN keep blocking whatever the permission says.
func TestAllowAfterFailedDoesNotSkipAnOpenStep(t *testing.T) {
	e := newEnv(t, nil)
	if _, err := e.engine().Run(t.Context(), engine.Spec{Kind: model.StepPreflight, Function: fnName, Desired: `{}`,
		Call: func(context.Context) (string, error) { return "", errors.New("connection reset") }}); err == nil {
		t.Fatal("setup")
	}
	en := e.resumeEngine(true)
	if _, err := en.Run(engine.AllowAfterFailed(t.Context()), kindSpec(model.StepPreflight, true)); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("err = %v, want the gate", err)
	}
}
