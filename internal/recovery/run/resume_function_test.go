package run

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// R3 attributes a step to a function only through STEP.function (contract-14). A row of a function kind that names none (written
// before the field existed) cannot be attributed, and Desired is never used to guess it: resume blocks, naming the step, and runs nothing.
func TestResumeBlocksAStepOfAFunctionKindThatNamesNoFunction(t *testing.T) {
	for _, kind := range []model.StepKind{model.StepUpdateCode, model.StepPublishVersion, model.StepPreflight} {
		t.Run(string(kind), func(t *testing.T) {
			e := newEnv(t)
			hash, opID := e.blockedOp(t)
			var row model.Step
			for _, st := range e.steps(t, opID) {
				if st.Kind == kind {
					row = st
				}
			}
			if row.Function == "" {
				t.Fatalf("setup: the engine did not record the function of the %s row: %+v", kind, row)
			}
			// What the ledger of an older version looked like: the same row, with no function. Its Desired still says things.
			if err := e.store.Do(t.Context(), store.UpdateRow(row.Key, row.Revision, []store.Change{store.Set("status", row.Status), store.Remove("function")})); err != nil {
				t.Fatal(err)
			}
			mutations := e.mutations()

			in, _ := e.resumeInput(t, hash)
			rep, err := Resume(t.Context(), e.execDeps(), in)
			var nf *StepWithoutFunctionError
			if !errors.As(err, &nf) || nf.Step != stepSeq(row) || nf.Kind != kind {
				t.Fatalf("err = %v, want StepWithoutFunctionError for step %d", err, stepSeq(row))
			}
			if rep.Result != "BLOCKED" || rep.Reason != string(model.BlockManualIntervention) || rep.ExitCode != ExitBlocked {
				t.Fatalf("report = %+v", rep)
			}
			if got := e.mutations(); got != mutations {
				t.Fatalf("resume changed AWS %d time(s) over a ledger it cannot attribute", got-mutations)
			}
			if op := e.op(t, opID); op.Status != model.OpBlocked || op.BlockReason != model.BlockManualIntervention || op.BlockedStep != stepSeq(row) {
				t.Fatalf("op = %+v", op)
			}
		})
	}
}

// The pending step gets the same answer from verifierFor: a function kind without a function is not resolved, a global kind
// (ENSURE_IAM, RECONCILE_HTTP_API) needs none.
func TestVerifierForNeedsTheFunctionOfAFunctionKind(t *testing.T) {
	r := &runner{}
	for _, k := range []model.StepKind{model.StepCreateFunction, model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion,
		model.StepUpdateUnpublishedField, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage, model.StepValidateService,
		model.StepSyncTriggers, model.StepDeleteFunction} {
		_, _, err := r.verifierFor(&Session{}, model.Step{Kind: k, Desired: `{"function":"svc-dev-a","version":"2"}`})
		if err == nil || !strings.Contains(err.Error(), "names no function") {
			t.Fatalf("%s: err = %v, want a refusal for the missing function (Desired must not stand in)", k, err)
		}
	}
	for _, k := range []model.StepKind{model.StepEnsureIAM, model.StepReconcileHTTPAPI} {
		if _, _, err := r.verifierFor(&Session{}, model.Step{Kind: k}); err != nil {
			t.Fatalf("%s is global and needs no function: %v", k, err)
		}
	}
}

// Two functions with the SAME Desired (the same code, the same ZIP) and an open UPDATE_CODE of one of them: the pending row is resolved
// against ITS function and no other. The Desired of UPDATE_CODE does not name the function, so before contract-14 the first step with that
// Desired was taken: here the first one (a) has its code applied and the pending one (b) does not, so pairing by Desired would
// confirm a change that b never got.
func TestPendingUpdateCodeIsResolvedAgainstItsOwnFunctionWhenTwoShareTheDesired(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-new") // AWS: a already has the new code, b does not
	e.serverlessFn("b", "code-old")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-new"}, pkgFn{key: "b", code: "code-new"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })

	nameA, nameB := e.names["a"], e.names["b"]
	sha, err := lambdasteps.CodeSHA256FromHex(pkgstore.SHA256Hex([]byte("code-new")))
	if err != nil {
		t.Fatal(err)
	}
	code := lambdasteps.Code{Bucket: rBucket, Key: "zip", ObjectVersion: "v1", CodeSHA256: sha}
	ca, cb := code, code
	ca.Function, cb.Function = nameA, nameB
	s.Plan.Steps = []PlanStep{
		{Index: 1, Kind: model.StepUpdateCode, Function: "a", Spec: StepSpec{Code: &ca}},
		{Index: 2, Kind: model.StepUpdateCode, Function: "b", Spec: StepSpec{Code: &cb}},
	}
	specs, err := s.r.probeSpecs(s, 1)
	if err != nil || len(specs) != 2 {
		t.Fatalf("probeSpecs: %d specs, %v", len(specs), err)
	}
	if specs[0].Desired != specs[1].Desired || specs[0].Function == specs[1].Function {
		t.Fatalf("setup: the two steps must share the Desired and differ in the function: %+v / %+v", specs[0], specs[1])
	}

	for fn, wantApplied := range map[string]bool{nameA: true, nameB: false} {
		pending := model.Step{Key: model.Key{PK: rPK, SK: model.StepSK(s.r.opID, 1)}, Kind: model.StepUpdateCode, Status: model.StepIntent, Function: fn, Desired: specs[0].Desired}
		verify, gotFn, err := s.r.verifierFor(s, pending)
		if err != nil || gotFn != fn {
			t.Fatalf("%s: verifier for %q, %v", fn, gotFn, err)
		}
		applied, _, err := verify(t.Context())
		if err != nil || applied != wantApplied {
			t.Fatalf("%s: applied = %v (%v), want %v: the pending row was resolved against another function", fn, applied, err, wantApplied)
		}
	}
}

// The Desired of a pending UPDATE_ALIAS only has to agree with the function its row names: another function there is a ledger the resume
// cannot trust, so it does not read AWS for it.
func TestPendingUpdateAliasWhoseDesiredNamesAnotherFunctionIsRefused(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	nameA := e.names["a"]
	pending := func(desiredFn string) model.Step {
		return model.Step{Kind: model.StepUpdateAlias, Function: nameA,
			Desired: `{"alias":"live","blue":"1","from":"1","function":"` + desiredFn + `","greenPercent":100,"version":"2"}`}
	}
	if _, fn, err := s.r.verifierFor(s, pending(nameA)); err != nil || fn != nameA {
		t.Fatalf("consistent row: %q, %v", fn, err)
	}
	if _, _, err := s.r.verifierFor(s, pending(e.names["a"]+"-other")); err == nil || !strings.Contains(err.Error(), "desired state says") {
		t.Fatalf("a Desired that names another function: err = %v", err)
	}
}

// The kit of a resume is armed to retry only when the ledger ends at a FAILED step, only for a resume, and only its first step.
func TestRetryIsArmedOnlyBehindAFailedStepOfAResumedOperation(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	s, res, _ := execute(t, e, e.execInput(h, "x1")) // the ledger ends at the FAILED PREFLIGHT
	build := func(retry bool) *Kit {
		k, err := newKit(t.Context(), kitInput{pk: rPK, opID: res.OpID, execID: "x", lease: s.Lease, store: e.store, clients: e.allClients(),
			clock: storeClock{s: e.store, sleep: e.clk.Sleep}, retryFailed: retry})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	if last, ok := build(false).Engine.Last(); !ok || last.Status != model.StepFailed {
		t.Fatalf("setup: the ledger ends at %+v", last)
	}
	if build(false).retry != nil {
		t.Fatal("a kit that is not a resume's must not retry behind a FAILED step")
	}
	k := build(true)
	if k.retry == nil || !k.retry.take() || k.retry.take() {
		t.Fatal("a resume's kit must be armed once behind a FAILED step: the first step is the retry, nothing after it is")
	}
	var none *retryRunner
	if none.take() {
		t.Fatal("a kit with nothing to retry took a retry")
	}
}

// A pending step that is not the last one of the ledger is a ledger a cut cannot leave: resume does not resolve "the last step" in its
// place (it would close the wrong row and run behind the open one), it blocks.
func TestResumeBlocksWhenThePendingStepIsNotTheLastOfTheLedger(t *testing.T) {
	e := newEnv(t)
	hash, opID := e.blockedOp(t)
	rows := e.steps(t, opID)
	last := rows[len(rows)-1]
	mk := func(seq int64, st model.StepStatus) model.Step {
		return model.Step{Key: model.Key{PK: rPK, SK: model.StepSK(opID, seq)}, Kind: model.StepPreflight, Status: st, Function: last.Function,
			Desired: last.Desired, ExecutionID: "hand", LeaseEpoch: last.LeaseEpoch, Revision: 1}
	}
	n := stepSeq(last)
	for _, row := range []model.Step{mk(n+1, model.StepIntent), mk(n+2, model.StepConfirmed)} {
		if err := e.store.Do(t.Context(), store.Create(row)); err != nil {
			t.Fatal(err)
		}
	}
	in, _ := e.resumeInput(t, hash)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if rep.Result != "BLOCKED" || rep.Reason != string(model.BlockManualIntervention) || err == nil || !strings.Contains(err.Error(), "is not the last step") {
		t.Fatalf("err = %v, report = %+v", err, rep)
	}
	if got := e.steps(t, opID)[n].Status; got != model.StepIntent {
		t.Fatalf("the pending step was changed to %s", got)
	}
}
