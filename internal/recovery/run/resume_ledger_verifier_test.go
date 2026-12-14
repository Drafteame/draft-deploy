package run

import (
	"context"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
)

// Two functions with the SAME Desired of an UPDATE_UNPUBLISHED_FIELD (for example the same reserved concurrency) and a pending
// step of the SECOND one: the verifier is the one of that function, never the first step with that Desired.
func TestPendingUpdateUnpublishedFieldIsResolvedAgainstItsOwnFunctionWhenTwoShareTheDesired(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })

	nameA, nameB := e.names["a"], e.names["b"]
	const desired = `{"field":"reserved","value":5}`
	verifier := func(tag string) engine.VerifyFunc {
		return func(context.Context) (bool, string, error) { return tag == nameB, tag, nil }
	}
	s.Plan.Steps = []PlanStep{
		{Index: 1, Kind: model.StepUpdateUnpublishedField, Function: "a", Spec: StepSpec{Runtime: []engine.Spec{{Kind: model.StepUpdateUnpublishedField, Function: nameA, Desired: desired, Verify: verifier(nameA)}}}},
		{Index: 2, Kind: model.StepUpdateUnpublishedField, Function: "b", Spec: StepSpec{Runtime: []engine.Spec{{Kind: model.StepUpdateUnpublishedField, Function: nameB, Desired: desired, Verify: verifier(nameB)}}}},
	}
	for _, fn := range []string{nameA, nameB} {
		pending := model.Step{Kind: model.StepUpdateUnpublishedField, Status: model.StepIntent, Function: fn, Desired: desired}
		verify, gotFn, err := s.r.verifierFor(s, pending)
		if err != nil || gotFn != fn {
			t.Fatalf("%s: verifier for %q, %v", fn, gotFn, err)
		}
		_, result, err := verify(t.Context())
		if err != nil || result != fn {
			t.Fatalf("%s: the verifier chosen is the one of %q (%v): the pending row was resolved against another function", fn, result, err)
		}
	}
}

// Two CREATE_FUNCTION steps in the plan and the pending one is the SECOND: its verifier reads AWS for ITS function (which
// exists, with the desired configuration), not for the first create of the plan (which does not exist).
func TestPendingCreateFunctionIsResolvedAgainstItsOwnCreateWhenThePlanHasTwo(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })

	create := func(name string) *lifecycle.CreateInput {
		return &lifecycle.CreateInput{Name: name, Role: "arn:aws:iam::123:role/r", Runtime: "provided.al2023", Handler: "bootstrap",
			Architecture: "arm64", MemoryMB: 128, TimeoutSec: 10, Env: map[string]string{"API_KEY": rSecret}}
	}
	missing, existing := rService+"-"+rStage+"-missing", e.names["a"]
	s.Plan.Steps = []PlanStep{
		{Index: 1, Kind: model.StepCreateFunction, Function: "missing", Spec: StepSpec{Create: create(missing)}},
		{Index: 2, Kind: model.StepCreateFunction, Function: "a", Spec: StepSpec{Create: create(existing)}},
	}
	for fn, wantApplied := range map[string]bool{missing: false, existing: true} {
		verify, gotFn, err := s.r.verifierFor(s, model.Step{Kind: model.StepCreateFunction, Status: model.StepIntent, Function: fn})
		if err != nil || gotFn != fn {
			t.Fatalf("%s: verifier for %q, %v", fn, gotFn, err)
		}
		applied, _, err := verify(t.Context())
		if err != nil || applied != wantApplied {
			t.Fatalf("%s: applied = %v (%v), want %v: the pending create was resolved against another CREATE_FUNCTION", fn, applied, err, wantApplied)
		}
	}
}
