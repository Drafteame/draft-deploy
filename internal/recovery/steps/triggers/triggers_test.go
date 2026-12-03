package triggers_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func TestSyncCreatesTheTriggersAsARecordedStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	res, err := e.steps(e.engine()).Sync(t.Context(), syncInput())
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if !reflect.DeepEqual(e.aws.mappingArns(), []string{queue}) {
		t.Fatalf("mappings = %v", e.aws.mappingArns())
	}
	if !reflect.DeepEqual(e.aws.ruleNames(), []string{fn + "-eb-orders", fn + "-schedule-nightly"}) {
		t.Fatalf("rules = %v", e.aws.ruleNames())
	}
	if len(e.aws.statements) != 2 {
		t.Fatalf("permissions = %d", len(e.aws.statements))
	}
	rows := e.ledger()
	if len(rows) != 1 || rows[0].Kind != model.StepSyncTriggers || !strings.Contains(rows[0].Desired, `"mode":"apply"`) {
		t.Fatalf("ledger = %+v", rows)
	}
	for _, r := range rows {
		if strings.Contains(r.Desired, secret) || strings.Contains(r.Result, secret) {
			t.Fatalf("the ledger has the payload: %+v", r)
		}
	}
}

func TestSyncTwiceKeepsOneOfEverything(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps(e.engine())
	for range 2 {
		if _, err := s.Sync(t.Context(), syncInput()); err != nil {
			t.Fatal(err) // the second AddPermission is a conflict: success
		}
	}
	if len(e.aws.mappings) != 1 || len(e.aws.rules) != 2 || len(e.aws.statements) != 2 {
		t.Fatalf("mappings %d rules %d permissions %d", len(e.aws.mappings), len(e.aws.rules), len(e.aws.statements))
	}
}

func TestAnExistingMappingIsUpdatedNotDuplicated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(queue, 1)
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	if e.aws.count("CreateEventSourceMapping") != 0 || e.aws.count("UpdateEventSourceMapping") != 1 {
		t.Fatalf("create %d update %d", e.aws.count("CreateEventSourceMapping"), e.aws.count("UpdateEventSourceMapping"))
	}
}

func TestNoEventsIsNoStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := syncInput()
	in.Events = nil
	res, err := e.steps(e.engine()).Sync(t.Context(), in)
	if err != nil || res.Seq != 0 || len(e.ledger()) != 0 {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

// Rule 5: the step reads between its writes, so the guard is right before each.
func TestGuardRunsRightBeforeEveryMutation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	ev := e.log.get()
	n := 0
	for i, name := range ev {
		switch name {
		case "CreateEventSourceMapping", "UpdateEventSourceMapping", "PutRule", "PutTargets", "AddPermission":
			n++
			if i == 0 || ev[i-1] != "guard" {
				t.Fatalf("%s at %d is not right after a guard: %v", name, i, ev)
			}
		}
	}
	if n != 1+3*2 {
		t.Fatalf("mutations = %d: %v", n, ev)
	}
}

func TestInvalidInputWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := syncInput()
	in.Events = []map[string]any{{"sqs": "not an object"}}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); !errors.Is(err, triggers.ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	if _, err := triggers.New(triggers.Config{}); !errors.Is(err, triggers.ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	if len(e.ledger()) != 0 || len(e.aws.calls) != 0 {
		t.Fatal("something was written or called")
	}
}

func TestVerifySyncReadsAWS(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps(e.engine())
	verify := s.VerifySync(syncInput())
	if ok, _, err := verify(t.Context()); ok || err != nil {
		t.Fatalf("empty: %v, %v", ok, err)
	}
	if _, err := s.Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := verify(t.Context()); !ok || err != nil {
		t.Fatalf("applied: %v, %v", ok, err)
	}
	for _, m := range e.aws.mappings {
		m.BatchSize = nil // a different batch size
	}
	if ok, _, _ := verify(t.Context()); ok {
		t.Fatal("a different batch size counts as applied")
	}
	e.aws.failOn = map[string]error{"ListEventSourceMappings": &smithy.GenericAPIError{Code: "ServiceException"}}
	if _, _, err := verify(t.Context()); err == nil {
		t.Fatal("a failed read must be an error")
	}
}

func TestAFailureBetweenTwoWritesIsFinishedByTheRerun(t *testing.T) {
	t.Parallel()
	ref := newEnv(t)
	if _, err := ref.steps(ref.engine()).Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	e.aws.failAfter = map[string]int{"PutTargets": 0}
	e.aws.failOn = map[string]error{"PutTargets": &smithy.GenericAPIError{Code: "InternalException"}}
	in := syncInput()
	_, err := e.steps(e.engine()).Sync(t.Context(), in)
	if !errors.Is(err, engine.ErrNotApplied) {
		t.Fatalf("err = %v", err)
	}
	in.Retry = true
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e.aws.ruleNames(), ref.aws.ruleNames()) || !reflect.DeepEqual(e.aws.mappingArns(), ref.aws.mappingArns()) || len(e.aws.statements) != len(ref.aws.statements) {
		t.Fatal("state differs from the uncut run")
	}
}

// Stale removal: the X5 gate.
func TestRemoveStaleNeverRunsBeforeValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping("arn:aws:sqs:us-east-1:123456789012:old", 10)
	e.aws.seedRule(fn + "-eb-old")
	s := e.steps(e.engine())
	if _, err := s.Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	_, err := s.RemoveStale(t.Context(), syncInput())
	if !errors.Is(err, triggers.ErrValidationPending) || telemetry.ClassifyError(err) != telemetry.ClassValidation {
		t.Fatalf("err = %v", err)
	}
	if e.aws.count("DeleteEventSourceMapping")+e.aws.count("DeleteRule")+e.aws.count("RemoveTargets")+e.aws.count("RemovePermission") != 0 || len(e.ledger()) != 1 {
		t.Fatal("something was deleted or written before the validation")
	}
	// A validation that skipped the healthcheck is not a validation.
	en := e.engine()
	e.validate(en, `{"healthcheck":"skipped"}`)
	if _, err := e.steps(en).RemoveStale(t.Context(), syncInput()); !errors.Is(err, triggers.ErrValidationPending) {
		t.Fatalf("skipped healthcheck: %v", err)
	}
}

func TestRemoveStaleAfterValidationDeletesOnlyWhatIsNotDeclared(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping("arn:aws:sqs:us-east-1:123456789012:old", 10)
	e.aws.seedRule(fn + "-eb-old")
	en := e.engine()
	s := e.steps(en)
	if _, err := s.Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	e.validate(en, `{"healthcheck":"passed"}`)
	res, err := s.RemoveStale(t.Context(), syncInput())
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if !reflect.DeepEqual(e.aws.mappingArns(), []string{queue}) {
		t.Fatalf("mappings = %v", e.aws.mappingArns())
	}
	if !reflect.DeepEqual(e.aws.ruleNames(), []string{fn + "-eb-orders", fn + "-schedule-nightly"}) {
		t.Fatalf("rules = %v", e.aws.ruleNames())
	}
	if _, ok := e.aws.statements["eb-"+fn+"-eb-old"]; ok {
		t.Fatal("the stale permission stayed")
	}
	ev := e.log.get()
	for i, name := range ev {
		switch name {
		case "DeleteEventSourceMapping", "RemoveTargets", "DeleteRule", "RemovePermission":
			if ev[i-1] != "guard" {
				t.Fatalf("%s is not right after a guard: %v", name, ev)
			}
		}
	}
	if ok, _, err := s.VerifyRemoveStale(syncInput())(t.Context()); !ok || err != nil {
		t.Fatalf("verify: %v, %v", ok, err)
	}
}

func TestRemoveStaleRefusesADirtyLedger(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	en := e.engine()
	e.aws.failOn = map[string]error{"PutRule": &smithy.GenericAPIError{Code: "ValidationException"}}
	s := e.steps(en)
	if _, err := s.Sync(t.Context(), syncInput()); err == nil {
		t.Fatal("no error")
	}
	_, err := e.steps(e.engine()).RemoveStale(t.Context(), syncInput())
	if !errors.Is(err, triggers.ErrLedgerNotClean) {
		t.Fatalf("err = %v", err)
	}
}

func TestStaleRulesAreKeptWhenThePackageDeclaresNoRules(t *testing.T) {
	t.Parallel() // parity with syncEvents
	e := newEnv(t)
	e.aws.seedRule(fn + "-eb-old")
	en := e.engine()
	s := e.steps(en)
	in := syncInput()
	in.Events = in.Events[:1] // only the SQS event
	if _, err := s.Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	e.validate(en, `{"healthcheck":"passed"}`)
	if _, err := s.RemoveStale(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if e.aws.count("DeleteRule") != 0 {
		t.Fatal("a rule was deleted although the package declares none")
	}
}

func TestStepSpanTelemetry(t *testing.T) {
	t.Parallel()
	t.Run("success", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		rec, ctx := telemetrytest.NewRecorder(t)
		if _, err := e.steps(e.engine()).Sync(ctx, syncInput()); err != nil {
			t.Fatal(err)
		}
		step := rec.One(t, telemetry.SpanStep)
		step.RequireAttr(t, "step.kind", "SYNC_TRIGGERS")
		step.RequireAttr(t, "step.function", fn)
		step.RequireAttr(t, "step.status", "CONFIRMED")
		step.RequireNoAttr(t, "error.class")
		if len(rec.Children(step)) != 2 {
			t.Fatalf("children = %d", len(rec.Children(step)))
		}
		telemetrytest.AssertNoValue(t, rec, secret)
	})
	t.Run("error path", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		rec, ctx := telemetrytest.NewRecorder(t)
		e.aws.failOn = map[string]error{"PutRule": &smithy.GenericAPIError{Code: "ValidationException", Message: "bad " + secret}}
		_, err := e.steps(e.engine()).Sync(ctx, syncInput())
		var failed *engine.StepFailedError
		if !errors.As(err, &failed) {
			t.Fatalf("err = %v", err)
		}
		step := rec.One(t, telemetry.SpanStep)
		step.RequireError(t, telemetry.ClassValidation)
		step.RequireAttr(t, "step.status", "FAILED")
		telemetrytest.AssertNoValue(t, rec, secret)
	})
	t.Run("gate refusal has a validation class", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		_, err := e.steps(e.engine()).RemoveStale(t.Context(), syncInput())
		if telemetry.ClassifyError(err) != telemetry.ClassValidation {
			t.Fatalf("class = %s", telemetry.ClassifyError(err))
		}
	})
}

// DEV-898: deleting an event source mapping runs the strong guard (a read of STATE); when it refuses, the mapping stays.
func TestRemoveStaleWithRefusingStrongGuardKeepsTheMappings(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping("arn:aws:sqs:us-east-1:123456789012:old", 10)
	en := e.engine()
	s, err := triggers.New(triggers.Config{Engine: en, Lambda: e.aws, EventBridge: e.aws, Permissions: permsFake{e.aws}, Ledger: e.store, PK: pk, OpID: opID,
		Guard: e.lease.Guard, StrongGuard: func(context.Context) error { return errors.New("lease lost to another owner") }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	e.validate(en, `{"healthcheck":"passed"}`)

	if _, err := s.RemoveStale(t.Context(), syncInput()); err == nil {
		t.Fatal("RemoveStale succeeded with a refusing strong guard")
	}
	if e.aws.count("DeleteEventSourceMapping") != 0 {
		t.Fatal("a mapping was deleted by a process that lost the lease")
	}
}
