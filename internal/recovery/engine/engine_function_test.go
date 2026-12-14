package engine_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const otherFn = "svc-dev-other"

// cutSpec is a step of function fn whose call cancels the context: the process
// "dies" with the step INTENT (canceled mid-call, nothing is written after).
func cutSpec(fn, desired string, cancel context.CancelFunc) engine.Spec {
	return engine.Spec{
		Kind: model.StepUpdateCode, Function: fn, Desired: desired,
		Call: func(ctx context.Context) (string, error) {
			cancel()
			return "", ctx.Err()
		},
	}
}

func okSpec(fn, desired string) engine.Spec {
	return engine.Spec{Kind: model.StepUpdateCode, Function: fn, Desired: desired, Call: func(context.Context) (string, error) { return "", nil }}
}

// writeTakeover writes what R2 writes: a TAKEOVER step CONFIRMED, after whatever
// step the ledger had (takeover.go: Takeover appends it at the next number).
func (e *env) writeTakeover(seq int64) {
	e.t.Helper()
	row := model.Step{
		Key:  model.Key{PK: pk, SK: model.StepSK(opID, seq)},
		Kind: model.StepTakeover, Status: model.StepConfirmed, ExecutionID: "exec-b", LeaseEpoch: e.lease.Epoch,
		PreviousOwner: "exec-a", ConfirmedBy: "run 4801/1 completed",
	}
	if _, err := e.lease.TransactInfo(e.t.Context(), store.Create(row)); err != nil {
		e.t.Fatal(err)
	}
}

func applied(context.Context) (bool, string, error) { return true, "", nil }

// (a) Two functions share the same Desired (same package). The process is cut with
// the UPDATE_CODE of the second one open: the ledger says which function it is.
func TestLedgerIdentifiesTheFunctionOfAnOpenStepWhenDesiredIsShared(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	const shared = `{"codeSha256":"abc"}`
	if _, err := e.engine().Run(t.Context(), okSpec(fnName, shared)); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(t.Context())
	if _, err := e.engine().Run(cctx, cutSpec(otherFn, shared, cancel)); err == nil {
		t.Fatal("the cut step must report an error")
	}

	steps := e.steps()
	if len(steps) != 2 || steps[0].Desired != steps[1].Desired {
		t.Fatalf("ledger = %+v", steps)
	}
	if steps[0].Function != fnName || steps[1].Function != otherFn {
		t.Fatalf("functions = %q, %q; want %q, %q", steps[0].Function, steps[1].Function, fnName, otherFn)
	}
	var open []model.Step
	for _, s := range e.steps() {
		if !s.Status.IsClosed() {
			open = append(open, s)
		}
	}
	if len(open) != 1 || open[0].Function != otherFn || open[0].Status != model.StepIntent {
		t.Fatalf("open steps = %+v, want only the INTENT of %s", open, otherFn)
	}
	// The resumed engine sees the same: its last step is that one, with its function.
	en := e.engine()
	if last, ok := en.Last(); !ok || last.Function != otherFn || last.Status != model.StepIntent {
		t.Fatalf("Last = %+v (%t)", last, ok)
	}
	if _, err := en.Resolve(t.Context(), engine.ResolveSpec{Verify: applied}); err != nil {
		t.Fatal(err)
	}
	if e.step(1).Function != fnName || e.step(2).Function != otherFn || e.step(2).Status != model.StepConfirmed {
		t.Fatalf("after resolve: %+v / %+v", e.step(1), e.step(2))
	}
}

func TestEngineWritesSpecFunctionOnTheIntentAndKeepsItOnClose(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	en := e.engine()
	called := false
	spec := e.spec(256)
	spec.Call = func(ctx context.Context) (string, error) {
		called = true
		if got := e.step(1); got.Function != fnName || got.Status != model.StepIntent {
			t.Errorf("INTENT row = %+v", got)
		}
		return e.setMemory(256)(ctx)
	}
	if _, err := en.Run(t.Context(), spec); err != nil || !called {
		t.Fatalf("run: %v (called %t)", err, called)
	}
	if got := e.step(1); got.Function != fnName || got.Status != model.StepConfirmed {
		t.Fatalf("closed row = %+v", got)
	}
	// A global step (no Spec.Function) stores none.
	if _, err := en.Run(t.Context(), engine.Spec{Kind: model.StepEnsureIAM, Desired: `{}`, Call: func(context.Context) (string, error) { return "", nil }}); err != nil {
		t.Fatal(err)
	}
	if got := e.step(2); got.Function != "" {
		t.Fatalf("global step function = %q", got.Function)
	}
}

// (b) R2 writes TAKEOVER CONFIRMED after an INTENT step. The gate must still see
// the INTENT: Resolve finds it and Run does not execute a new step meanwhile.
func TestOpenIntentBehindATakeoverRowIsStillTheLastStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	if _, err := e.engine().Run(t.Context(), okSpec(fnName, `{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(t.Context())
	if _, err := e.engine().Run(cctx, cutSpec(otherFn, `{"n":2}`, cancel)); err == nil {
		t.Fatal("cut expected")
	}
	e.writeTakeover(3)

	en := e.engine()
	last, ok := en.Last()
	if !ok || last.Kind != model.StepUpdateCode || last.Status != model.StepIntent || last.Function != otherFn {
		t.Fatalf("Last = %+v (%t), want the INTENT of %s, not the TAKEOVER", last, ok, otherFn)
	}
	if en.Next() != 4 {
		t.Fatalf("Next = %d, want 4 (the TAKEOVER keeps its number)", en.Next())
	}
	ran := false
	next := okSpec(otherFn, `{"n":3}`) // same lane as the open INTENT: the gate is per lane
	next.Call = func(context.Context) (string, error) { ran = true; return "", nil }
	_, err := en.Run(t.Context(), next)
	var pe *engine.PreviousNotConfirmedError
	if !errors.As(err, &pe) || pe.Seq != 2 || pe.Status != model.StepIntent || ran {
		t.Fatalf("Run with the INTENT open: err = %v, ran = %t", err, ran)
	}
	if got := len(e.steps()); got != 3 {
		t.Fatalf("a step was written: %d rows", got)
	}
	res, err := en.Resolve(t.Context(), engine.ResolveSpec{Verify: applied})
	if err != nil || res.Seq != 2 || res.Status != model.StepConfirmed {
		t.Fatalf("Resolve = %+v, %v", res, err)
	}
	// Resolved: the next step runs, and gets number 4.
	res, err = en.Run(t.Context(), next)
	if err != nil || !ran || res.Seq != 4 {
		t.Fatalf("Run after resolve = %+v, %v (ran %t)", res, err, ran)
	}
}

func TestLedgerWithOnlyATakeoverRowHasNoLastStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.writeTakeover(1)
	en := e.engine()
	if last, ok := en.Last(); ok {
		t.Fatalf("Last = %+v, want none", last)
	}
	if _, err := en.Resolve(t.Context(), engine.ResolveSpec{Verify: applied}); !errors.Is(err, engine.ErrNothingToResolve) {
		t.Fatalf("Resolve = %v", err)
	}
	if res, err := en.Run(t.Context(), okSpec(fnName, `{}`)); err != nil || res.Seq != 2 {
		t.Fatalf("Run = %+v, %v", res, err)
	}
}

// A takeover row behind a FAILED step: AfterFailed keeps its meaning.
func TestTakeoverRowBehindAFailedStepKeepsTheFailedGate(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	spec := okSpec(fnName, `{"n":1}`)
	spec.Call = func(context.Context) (string, error) {
		return "", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad")}
	}
	if _, err := e.engine().Run(t.Context(), spec); err == nil {
		t.Fatal("expected FAILED")
	}
	e.writeTakeover(2)
	en := e.engine()
	if _, err := en.Run(t.Context(), okSpec(fnName, `{"n":2}`)); err == nil {
		t.Fatal("a FAILED step still blocks behind a TAKEOVER row")
	}
	after := okSpec(fnName, `{"n":2}`)
	after.AfterFailed = true
	if res, err := en.Run(t.Context(), after); err != nil || res.Seq != 3 {
		t.Fatalf("AfterFailed run = %+v, %v", res, err)
	}
}

// (c) Regression: with no TAKEOVER row the ledger behaves as before.
func TestWithoutTakeoverRowsLastAndGateAreUnchanged(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	cctx, cancel := context.WithCancel(t.Context())
	if _, err := e.engine().Run(cctx, cutSpec(fnName, `{"n":1}`, cancel)); err == nil {
		t.Fatal("cut expected")
	}
	en := e.engine()
	if last, ok := en.Last(); !ok || last.Status != model.StepIntent || en.Next() != 2 {
		t.Fatalf("Last = %+v (%t), Next = %d", last, ok, en.Next())
	}
	var pe *engine.PreviousNotConfirmedError
	if _, err := en.Run(t.Context(), okSpec(fnName, `{"n":2}`)); !errors.As(err, &pe) || pe.Seq != 1 {
		t.Fatalf("Run = %v", err)
	}
	if _, err := en.Resolve(t.Context(), engine.ResolveSpec{Verify: applied}); err != nil {
		t.Fatal(err)
	}
	if res, err := en.Run(t.Context(), okSpec(fnName, `{"n":2}`)); err != nil || res.Seq != 2 {
		t.Fatalf("Run = %+v, %v", res, err)
	}
}

// (d) A row written before Step.Function existed (no attribute) decodes the same
// and the engine works with it; there is no fallback that invents the function.
func TestRowWithoutFunctionDecodesAndTheEngineKeepsWorking(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	old := model.Step{
		Key:  model.Key{PK: pk, SK: model.StepSK(opID, 1)},
		Kind: model.StepUpdateCode, Status: model.StepIntent, Desired: `{"n":1}`, ExecutionID: "exec-a", LeaseEpoch: e.lease.Epoch,
	}
	if _, err := e.lease.TransactInfo(t.Context(), store.Create(old)); err != nil {
		t.Fatal(err)
	}
	en := e.engine()
	if last, ok := en.Last(); !ok || last.Function != "" || last.Desired != `{"n":1}` || last.Status != model.StepIntent {
		t.Fatalf("Last = %+v (%t)", last, ok)
	}
	if _, err := en.Resolve(t.Context(), engine.ResolveSpec{Verify: applied}); err != nil {
		t.Fatal(err)
	}
	if got := e.step(1); got.Function != "" || got.Status != model.StepConfirmed {
		t.Fatalf("row = %+v", got)
	}
}

// Spec.Function is a PLAIN function name (no ARN, no name:alias, no path); and the
// kinds where a step is about exactly one function need it.
func TestSpecFunctionIsValidated(t *testing.T) {
	t.Parallel()
	call := func(context.Context) (string, error) { return "", nil }
	cases := map[string]struct {
		kind model.StepKind
		fn   string
		ok   bool
	}{
		"plain":                   {model.StepUpdateCode, "svc-dev-api", true},
		"arn":                     {model.StepUpdateCode, "arn:aws:lambda:us-east-1:123456789012:function:svc-dev-api", false},
		"name and alias":          {model.StepUpdateCode, "svc-dev-api:live", false},
		"path":                    {model.StepUpdateAlias, "functions/api", false},
		"arn on an optional kind": {model.StepSyncTriggers, "arn:aws:lambda:us-east-1:123456789012:function:f", false},
		"create without":          {model.StepCreateFunction, "", false},
		"code without":            {model.StepUpdateCode, "", false},
		"config without":          {model.StepUpdatePublishedConfig, "", false},
		"publish without":         {model.StepPublishVersion, "", false},
		"delete without":          {model.StepDeleteFunction, "", false},
		"alias without":           {model.StepUpdateAlias, "", false},
		"field without":           {model.StepUpdateUnpublishedField, "", false},
		"preflight without":       {model.StepPreflight, "", false},
		"validate without":        {model.StepValidateService, "", false},
		"validate stage without":  {model.StepValidateStage, "", false},
		"triggers without":        {model.StepSyncTriggers, "", true},
		"iam global":              {model.StepEnsureIAM, "", true},
		"http api global":         {model.StepReconcileHTTPAPI, "", true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			_, err := e.engine().Run(t.Context(), engine.Spec{Kind: c.kind, Function: c.fn, Desired: `{}`, Call: call})
			if c.ok {
				if err != nil {
					t.Fatalf("Run = %v", err)
				}
				return
			}
			if !errors.Is(err, engine.ErrInvalidSpec) {
				t.Fatalf("Run = %v, want ErrInvalidSpec", err)
			}
			if n := len(e.steps()); n != 0 {
				t.Fatalf("an invalid spec wrote %d rows", n)
			}
		})
	}
}

// Resolve puts the function of the step row on its span when the caller gives none,
// and the caller's value wins when it gives one.
func TestResolveSpanCarriesTheFunctionOfTheStepRow(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ given, want string }{"from the row": {"", otherFn}, "explicit": {"explicit-fn", "explicit-fn"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			cctx, cancel := context.WithCancel(t.Context())
			if _, err := e.engine().Run(cctx, cutSpec(otherFn, `{"n":1}`, cancel)); err == nil {
				t.Fatal("cut expected")
			}
			rec, ctx := telemetrytest.NewRecorder(t)
			if _, err := e.engine().Resolve(ctx, engine.ResolveSpec{Function: tc.given, Verify: applied}); err != nil {
				t.Fatal(err)
			}
			rec.One(t, telemetry.SpanStep).RequireAttr(t, "step.function", tc.want)
		})
	}
}

// Last() after a CONFIRMED step is that step; two TAKEOVER rows in a row behind an
// open INTENT change nothing and the numbers keep counting after them.
func TestLastAfterConfirmedAndTwoTakeoverRowsInARow(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	en := e.engine()
	if _, err := en.Run(t.Context(), okSpec(fnName, `{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	if last, ok := e.engine().Last(); !ok || last.Status != model.StepConfirmed || last.Function != fnName || e.engine().Next() != 2 {
		t.Fatalf("Last after CONFIRMED = %+v (%t)", last, ok)
	}
	cctx, cancel := context.WithCancel(t.Context())
	if _, err := e.engine().Run(cctx, cutSpec(otherFn, `{"n":2}`, cancel)); err == nil {
		t.Fatal("cut expected")
	}
	e.writeTakeover(3)
	e.writeTakeover(4)

	en = e.engine()
	if last, ok := en.Last(); !ok || last.Status != model.StepIntent || last.Function != otherFn || en.Next() != 5 {
		t.Fatalf("Last = %+v (%t), Next = %d", last, ok, en.Next())
	}
	var pe *engine.PreviousNotConfirmedError
	if _, err := en.Run(t.Context(), okSpec(otherFn, `{"n":3}`)); !errors.As(err, &pe) || pe.Seq != 2 {
		t.Fatalf("Run = %v", err)
	}
	if _, err := en.Resolve(t.Context(), engine.ResolveSpec{Verify: applied}); err != nil {
		t.Fatal(err)
	}
	if res, err := en.Run(t.Context(), okSpec(fnName, `{"n":3}`)); err != nil || res.Seq != 5 {
		t.Fatalf("Run = %+v, %v", res, err)
	}
	en = e.engine()
	if last, ok := en.Last(); !ok || last.Kind != model.StepUpdateCode || last.Function != fnName || en.Next() != 6 {
		t.Fatalf("new engine: Last = %+v (%t), Next = %d", last, ok, en.Next())
	}
}
