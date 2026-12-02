package run

// DEV-963: a re-run of the package that is already live. Same package, nothing to change: the deploy
// ends OK, every function NOOP, and NO new generation (so `revert` to N-1 still goes to the last real
// release). Same package with a difference in AWS: it is reconciled and closes generation +1 with a new
// baseline. A, then B, then A again: stale, as before.

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// rspService is a service of one function whose package has the code that is live.
func rspService(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"})
}

func rspRequireNoop(t *testing.T, e *env, rep Report, err error, firstOp string) model.Op {
	t.Helper()
	if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) || !rep.NoChange || rep.ClosedGeneration != 0 {
		t.Fatalf("re-run of the live package: %v, %+v, want exit 0, SUCCEEDED, noChange, no closed generation", err, rep)
	}
	if rep.OperationID == "" || rep.OperationID == firstOp {
		t.Fatalf("operation id %q: a NOOP re-run is its own operation, not %q", rep.OperationID, firstOp)
	}
	op := e.op(t, rep.OperationID)
	if op.Status != model.OpNoop || op.Phase != model.PhaseDone || op.ClosedGeneration != 0 {
		t.Fatalf("op = %+v, want NOOP, DONE, no closedGeneration", op)
	}
	return op
}

// (1) Same package, no change: OK, NOOP, no mutation in AWS, generation and baseline untouched, and again.
func TestSamePackage_NoChangeIsNoopWithoutNewGeneration(t *testing.T) {
	// The fake observes the code the fixture was created with, so "live" and package carry the same code:
	// the first deploy has no step and closes generation 2 (as any deploy does).
	e, h := rspService(t)
	rep1, err := rarDeploy(t, e, h, "req-1", 0)
	if err != nil || rep1.ExitCode != ExitOK || rep1.ClosedGeneration != 2 {
		t.Fatalf("first deploy: %v, %+v", err, rep1)
	}
	st := e.cbvState(t)
	requireFree(t, st, 2)
	mutations, served := e.mutations(), e.aliasVersion(t, "a")

	rep2, err := rarDeploy(t, e, h, "req-2", 0)
	op := rspRequireNoop(t, e, rep2, err, rep1.OperationID)
	if op.BaseGeneration != 2 {
		t.Fatalf("noop op base generation = %d, want 2", op.BaseGeneration)
	}
	e.requireNoWrite(t, mutations, "a re-run with nothing to change")
	after := e.cbvState(t)
	requireFree(t, after, 2)
	if after.baselineRef != st.baselineRef || after.baselineSHA != st.baselineSHA {
		t.Fatalf("baseline moved: %+v -> %+v", st, after)
	}
	if v := e.aliasVersion(t, "a"); v != served {
		t.Fatalf("alias serves %q, want %q (unchanged)", v, served)
	}

	// Once more: the NOOP is not "the operation that closed generation 2", so the package is still accepted.
	rep3, err := rarDeploy(t, e, h, "req-3", 0)
	rspRequireNoop(t, e, rep3, err, rep1.OperationID)
	requireFree(t, e.cbvState(t), 2)

	// The same request id answers the NOOP again, writes nothing.
	rows := e.ddb.Len()
	again, err := rarDeploy(t, e, h, "req-3", 0)
	if err != nil || !again.NoChange || again.OperationID != rep3.OperationID || again.ExitCode != ExitOK {
		t.Fatalf("same request id: %v, %+v, want the NOOP of %s", err, again, rep3.OperationID)
	}
	if n := e.ddb.Len(); n != rows {
		t.Fatalf("rows = %d, want %d: a repeated request id writes nothing", n, rows)
	}
}

// (2) Same package, AWS differs from it (concurrency put by hand, not baseline drift): reconciled, generation +1
// and a new baseline. The package is still the last release, so the next re-run is a NOOP at generation 3.
func TestSamePackage_WithDifferenceIsReconciledInANewGeneration(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a", config: preparedConfig(nil, nil)})
	deploy := func(req string) (Report, error) {
		in := e.execInput(h, "x-"+req)
		in.RequestID = req
		return Deploy(t.Context(), e.execDeps(), in)
	}
	rep1, err := deploy("req-1")
	if err != nil || rep1.ClosedGeneration != 2 {
		t.Fatalf("first deploy: %v, %+v", err, rep1)
	}
	first := e.cbvState(t)
	e.externalConcurrency(t)

	rep2, err := deploy("req-2")
	if err != nil || rep2.ExitCode != ExitOK || rep2.Result != string(model.OpSucceeded) || rep2.NoChange || rep2.ClosedGeneration != 3 {
		t.Fatalf("re-run with a difference: %v, %+v, want SUCCEEDED closing generation 3", err, rep2)
	}
	op := e.op(t, rep2.OperationID)
	if op.Status != model.OpSucceeded || op.BaseGeneration != 2 || op.ClosedGeneration != 3 {
		t.Fatalf("op = %+v, want SUCCEEDED, base 2, closed 3", op)
	}
	st := e.cbvState(t)
	requireFree(t, st, 3)
	if st.baselineRef == first.baselineRef {
		t.Fatal("the reconcile kept the old baseline")
	}
	if r, p := e.finalConcurrency(t); r != nil || p != nil {
		t.Fatal("the difference was not reconciled")
	}

	rep3, err := deploy("req-3")
	rspRequireNoop(t, e, rep3, err, rep2.OperationID)
	requireFree(t, e.cbvState(t), 3)
}

// (3) A, then B, then A again: the last close is B's, so A is stale (reauthorize or revert), nothing is written.
func TestSamePackage_ABAIsStale(t *testing.T) {
	e, hA := rspService(t)
	if rep, err := rarDeploy(t, e, hA, "req-1", 0); err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("deploy A: %v, %+v", err, rep)
	}
	hB := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	if rep, err := rarDeploy(t, e, hB, "req-2", 0); err != nil || rep.ExitCode != ExitOK || rep.ClosedGeneration != 3 {
		t.Fatalf("deploy B: %v, %+v", err, rep)
	}
	mutations, rows := e.mutations(), e.ddb.Len()

	rep, err := rarDeploy(t, e, hA, "req-3", 0)
	rarRequireStale(t, e, rep, err, mutations, rows, 3)
}
