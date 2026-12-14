//go:build faultinject

package run

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// sameDesiredScenario changes the memory of two functions to the same value: their UPDATE_PUBLISHED_CONFIG steps have the SAME Desired
// and differ only in the function they touch. (The Desired of UPDATE_UNPUBLISHED_FIELD names the function, so it is never shared;
// the one of UPDATE_CODE carries the ZIP key of each function and is covered by a unit test that shares it by hand.)
func sameDesiredScenario(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	cfg := baseConfig()
	cfg["memorySize"] = set(256)
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a", config: cfg}, pkgFn{key: "b", code: "code-b", config: cfg})
}

// Two functions with the same Desired and a cut with an open step of ONE of them: resume resolves exactly that function (STEP.function)
// and leaves the other alone. Cut before the call of the second function's step (AWS has nothing) the row must end FAILED, as b's
// verifier says; pairing by Desired would have used a's verifier, which says "applied" (a has its memory), and confirmed a change
// b never got. Cut after the call (AWS has it) the row ends CONFIRMED. Either way the deploy ends as an uncut one and the other function's
// step is not sent again.
func TestResumeOfTwoFunctionsWithTheSameDesiredResolvesTheFunctionOfThePendingStep(t *testing.T) {
	ref, h := sameDesiredScenario(t)
	_, res, err := executeSha(t, ref, ref.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("uncut deploy: %v", err)
	}
	want := ref.outcome(t, res.OpID)
	kind := model.StepUpdatePublishedConfig
	var configRows []model.Step
	for _, row := range ref.steps(t, res.OpID) {
		if row.Kind == kind {
			configRows = append(configRows, row)
		}
	}
	if len(configRows) != 2 || configRows[0].Desired != configRows[1].Desired || configRows[0].Function == configRows[1].Function {
		t.Fatalf("setup: want two %s rows with the same Desired and different functions: %+v", kind, configRows)
	}
	second := configRows[1]

	for ph, wantStatus := range map[fault.Phase]model.StepStatus{fault.AfterIntent: model.StepFailed, fault.AfterCall: model.StepConfirmed} {
		t.Run(string(ph), func(t *testing.T) {
			e, h := sameDesiredScenario(t)
			hook, err := faults.NewCutHook(fmt.Sprintf("%d:%s", stepSeq(second), ph), func(step string, p fault.Phase) error { panic(cutPanic{step, string(p)}) })
			if err != nil {
				t.Fatal(err)
			}
			restore := faults.Install(hook)
			t.Cleanup(restore)
			s, died := runUntilCut(t, e, e.execInput(h, "x1"))
			restore()
			if !died {
				t.Fatal("no cut")
			}
			opID := s.r.opID
			e.die(s)
			cut := e.steps(t, opID)[stepSeq(second)-1]
			if cut.Status != model.StepIntent || cut.Function != second.Function || cut.Kind != kind {
				t.Fatalf("setup: the cut left %+v, want an open %s of %s", cut, kind, second.Function)
			}

			in, _ := e.resumeInput(t, h)
			rep, err := Resume(t.Context(), e.shaDeps(), in)
			if err != nil || rep.Result != "SUCCEEDED" {
				t.Fatalf("Resume: %v (%+v)", err, rep)
			}
			closed := e.steps(t, opID)[stepSeq(second)-1]
			if closed.Status != wantStatus {
				t.Fatalf("the pending step of %s was closed %s, want %s: it was resolved against the wrong function", closed.Function, closed.Status, wantStatus)
			}
			if got := e.outcome(t, opID); !reflect.DeepEqual(got, want) {
				t.Fatalf("after the cut and the resume\n got %+v\nwant %+v", got, want)
			}
			// The first function's step is done and verified: it is not sent again, and there is one retry of the second only when AWS lacked it.
			configs := map[string]int{}
			for _, row := range e.steps(t, opID) {
				if row.Kind == kind && row.Status == model.StepConfirmed {
					configs[row.Function]++
				}
			}
			if configs[configRows[0].Function] != 1 || configs[second.Function] != 1 {
				t.Fatalf("CONFIRMED %s rows by function = %v, want one each", kind, configs)
			}
		})
	}
}

// A deploy whose only change is a field outside the version (reserved concurrency) has that step first: cut before its call, resume closes
// it FAILED (AWS has nothing) and the step that goes next is the retry of it, which runtimeField sends straight to the engine and
// so must carry Spec.AfterFailed itself.
func TestResumeRetriesAFieldStepOutsideTheVersionBehindItsOwnFailedRow(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["concurrency"] = set(5)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a", config: cfg})
	hook, err := faults.NewCutHook("1:"+string(fault.AfterIntent), func(step string, p fault.Phase) error { panic(cutPanic{step, string(p)}) })
	if err != nil {
		t.Fatal(err)
	}
	restore := faults.Install(hook)
	t.Cleanup(restore)
	s, died := runUntilCut(t, e, e.execInput(h, "x1"))
	restore()
	if !died {
		t.Fatal("no cut")
	}
	opID := s.r.opID
	e.die(s)
	if row := e.steps(t, opID)[0]; row.Kind != model.StepUpdateUnpublishedField || row.Status != model.StepIntent {
		t.Fatalf("setup: the cut left %+v", row)
	}

	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.shaDeps(), in)
	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	rows := e.steps(t, opID)
	if rows[0].Status != model.StepFailed {
		t.Fatalf("the pending field step was closed %s, want FAILED (AWS did not have it)", rows[0].Status)
	}
	retried := false
	for _, row := range rows[1:] {
		retried = retried || (row.Kind == model.StepUpdateUnpublishedField && row.Function == rows[0].Function && row.Status == model.StepConfirmed)
	}
	if !retried {
		t.Fatalf("the field step was not retried behind its FAILED row: %+v", rows)
	}
}

// Every lane has its own retry permission behind a FAILED row: with the field step of a cut at its INTENT (closed FAILED by the
// resume) and another function whose field step had already ended FAILED, both are retried and the resume finishes.
func TestResumeRetriesTheFieldStepOfEveryLaneBehindItsOwnFailedRow(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	cfg := baseConfig()
	cfg["concurrency"] = set(5)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a", config: cfg}, pkgFn{key: "b", code: "code-b", config: cfg})
	hook, err := faults.NewCutHook("1:"+string(fault.AfterIntent), func(step string, p fault.Phase) error { panic(cutPanic{step, string(p)}) })
	if err != nil {
		t.Fatal(err)
	}
	restore := faults.Install(hook)
	t.Cleanup(restore)
	s, died := runUntilCut(t, e, e.execInput(h, "x1"))
	restore()
	if !died {
		t.Fatal("no cut")
	}
	opID := s.r.opID
	e.die(s)
	first := e.steps(t, opID)[0]
	if first.Kind != model.StepUpdateUnpublishedField || first.Status != model.StepIntent {
		t.Fatalf("setup: the cut left %+v", first)
	}
	other := e.names["b"]
	if first.Function == other {
		other = e.names["a"]
	}
	// The other function's field step ended FAILED before the process died (its lane failed on its own).
	if err := e.store.Do(t.Context(), store.Create(model.Step{Key: model.Key{PK: rPK, SK: model.StepSK(opID, stepSeq(first)+1)}, Kind: model.StepUpdateUnpublishedField,
		Status: model.StepFailed, Function: other, Desired: first.Desired, ExecutionID: first.ExecutionID, LeaseEpoch: first.LeaseEpoch, Revision: 1})); err != nil {
		t.Fatal(err)
	}
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.shaDeps(), in)
	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	retried := map[string]bool{}
	for _, row := range e.steps(t, opID) {
		if row.Kind == model.StepUpdateUnpublishedField && row.Status == model.StepConfirmed {
			retried[row.Function] = true
		}
	}
	if !retried[first.Function] || !retried[other] {
		t.Fatalf("CONFIRMED field steps by function = %v, want both retried behind their own FAILED row", retried)
	}
}
