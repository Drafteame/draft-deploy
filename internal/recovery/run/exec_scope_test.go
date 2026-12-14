package run

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// uploadScoped is `prepare --function key`: a package of one function with Manifest.Scope.
func (e *env) uploadScoped(base *int64, f pkgFn) string {
	e.t.Helper()
	cfg := f.config
	if cfg == nil {
		cfg = baseConfig()
	}
	zip := []byte(f.code)
	m := model.Manifest{Version: model.ManifestVersion, Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Scope: f.key,
		BaseGeneration: base, Functions: map[string]model.ManifestFunction{
			f.key: {Name: rService + "-" + rStage + "-" + f.key, ZipSHA256: pkgstore.SHA256Hex(zip), Config: cfg},
		}}
	h, err := pkgstore.ComputeHash(m)
	if err != nil {
		e.t.Fatal(err)
	}
	m.Hash = h
	fn := m.Functions[f.key]
	fn.ZipKey = pkgstore.ZipKey(rService, rStage, h, f.key)
	m.Functions[f.key] = fn
	if _, err := e.pkgs.Upload(e.t.Context(), m, map[string][]byte{f.key: zip}); err != nil {
		e.t.Fatalf("upload: %v", err)
	}
	return h
}

func (e *env) fourFunctions() {
	for _, k := range []string{"a", "b", "c", "d"} {
		e.serverlessFn(k, "code-"+k)
	}
	e.seedService()
}

func (e *env) revisionOf(t *testing.T, key string) string {
	t.Helper()
	out, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: ptr(e.names[key])})
	if err != nil {
		t.Fatal(err)
	}
	return ptrVal(out.Configuration.RevisionId)
}

func (e *env) baselineOf(t *testing.T, gen int64) model.Snapshot {
	t.Helper()
	st, err := e.store.GetState(t.Context(), rPK)
	if err != nil {
		t.Fatal(err)
	}
	if st.Generation != gen {
		t.Fatalf("generation %d, want %d", st.Generation, gen)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	return doc.Snapshot
}

// --function of a four-function service: only the selected function is observed, built into the
// package, planned and moved; the other three are not touched, not deleted (the manifest lacks
// them), have no FUNCTION row, and the new baseline carries them over, so a normal deploy that
// follows sees no drift.
func TestScopedDeployTouchesOnlyTheSelectedFunctionAndCarriesTheRest(t *testing.T) {
	e := newEnv(t)
	e.fourFunctions()
	before := e.baselineOf(t, 1)
	revs := map[string]string{}
	for _, k := range []string{"a", "c", "d"} {
		revs[k] = e.revisionOf(t, k)
	}
	var observed []string
	d := e.execDeps()
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		for _, tg := range targets {
			observed = append(observed, tg.Key)
		}
		snap, err := e.observe(ctx, aliasName, targets)
		e.codes["b"] = "code-b2" // after the plan's observation the fixture knows the code AWS will have
		return snap, err
	}
	h := e.uploadScoped(i64(1), pkgFn{key: "b", code: "code-b2"})
	in := e.execInput(h, "x1")
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("Execute: %v %+v", err, res)
	}
	for _, k := range observed {
		if k != "b" {
			t.Fatalf("observed %v: only b is in scope", observed)
		}
	}
	for _, st := range e.steps(t, s.Op.SK[len("OP#"):]) {
		if st.Function != "" && st.Function != e.names["b"] && st.Function != "b" {
			t.Fatalf("step %s of %q is outside the scope", st.Kind, st.Function)
		}
		if st.Kind == model.StepDeleteFunction {
			t.Fatalf("a --function deploy deleted something")
		}
	}
	rows, err := e.store.ListFunctions(t.Context(), rPK, s.Op.SK[len("OP#"):])
	if err != nil || len(rows) != 1 {
		t.Fatalf("FUNCTION rows %d err %v, want only b", len(rows), err)
	}
	if e.aliasVersion(t, "b") != "2" {
		t.Fatalf("b serves %s", e.aliasVersion(t, "b"))
	}
	for k, rev := range revs {
		if got := e.revisionOf(t, k); got != rev {
			t.Fatalf("%s was touched: revision %s -> %s", k, rev, got)
		}
		if e.aliasVersion(t, k) != "1" || len(e.versionsOf(t, k)) != 1 {
			t.Fatalf("%s moved or published", k)
		}
	}
	after := e.baselineOf(t, 2)
	if len(after.Functions) != 4 {
		t.Fatalf("baseline has %d functions, want the 4", len(after.Functions))
	}
	for _, k := range []string{"a", "c", "d"} {
		if got, want := after.Functions[k], before.Functions[k]; !snapEq(got, want) {
			t.Fatalf("%s was not carried over as it was:\n%+v\n%+v", k, got, want)
		}
	}
	if after.Functions["b"].AliasRouting["2"] != 1 {
		t.Fatalf("b in the baseline: %+v", after.Functions["b"])
	}

	// A normal deploy right after: no false drift on any function.
	h2 := e.uploadPkg(i64(2),
		pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b2"}, pkgFn{key: "c", code: "code-c"}, pkgFn{key: "d", code: "code-d"})
	_, res2, err := execute(t, e, e.execInput(h2, "x2"))
	if err != nil || res2.Status != model.OpSucceeded {
		t.Fatalf("normal deploy after --function: %v %+v", err, res2)
	}
}

func snapEq(a, b model.FunctionSnapshot) bool {
	return a.Name == b.Name && a.Exists == b.Exists && a.RevisionID == b.RevisionID && a.AliasRevID == b.AliasRevID &&
		a.AliasName == b.AliasName && slices.Equal(a.Versions, b.Versions) && a.PublishedCodeSHA256 == b.PublishedCodeSHA256
}

// Drift on a function out of the scope does not block a --function deploy (main has no gate; the
// gate stays on the selected function), and the drifted function is carried over as the baseline had it.
func TestScopedDeployIgnoresDriftOutsideTheScope(t *testing.T) {
	e := newEnv(t)
	e.fourFunctions()
	e.extraVersions(t, "c", 1) // someone changes c by hand
	h := e.uploadScoped(i64(1), pkgFn{key: "b", code: "code-b2"})
	d := e.execDeps()
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		snap, err := e.observe(ctx, aliasName, targets)
		e.codes["b"] = "code-b2"
		return snap, err
	}
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	if res, err := s.Execute(); err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("%v %+v", err, res)
	}
	if _, ok := e.baselineOf(t, 2).Functions["c"]; !ok {
		t.Fatal("c was dropped from the baseline")
	}
}

// A --function deploy of a service with no STATE is refused: the onboarding needs the whole service.
func TestScopedDeployRefusesAnUnonboardedService(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	h := e.uploadScoped(nil, pkgFn{key: "b", code: "code-b2"})
	if _, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1")); err == nil {
		t.Fatal("Run accepted a --function deploy with no STATE")
	}
}

// Rollback of a --function operation restores only that function and carries the rest of the
// baseline over: the other functions are neither restored nor read into the new baseline.
func TestScopedDeployRollbackRestoresOnlyTheSelectedFunction(t *testing.T) {
	e := newEnv(t)
	e.fourFunctions()
	before := e.baselineOf(t, 1)
	h := e.uploadScoped(i64(1), pkgFn{key: "b", code: "code-b2"})
	d := e.execDeps()
	pl := &pendingMoveLambda{shaLambda: d.Clients.Lambda.(shaLambda), failAllReads: true}
	d.Clients.Lambda, d.Clients.Reader = pl, pl
	e.lam.LoseResponse("UpdateAlias", 1) // the move is applied, the answer is lost and nobody can verify it
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	e.codes["b"] = "code-b2" // after the plan's observation
	r, _ := s.Execute()
	if r.Status != model.OpBlocked {
		t.Fatalf("setup: %+v", r)
	}
	e.die(s)
	e.codes["b"] = "code-b"    // the rollback goes back to the old code
	e.extraVersions(t, "c", 1) // c changes while the deploy is blocked: it is out of scope, so the rollback does not read it
	gh := fakes.NewGitHub()
	gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
	rb, err := recover.Rollback(t.Context(), recover.RollbackDeps{
		Store: e.store, Baseline: e.bl, GitHub: gh, Sleep: e.clk.Sleep,
		Clients: recover.RollbackClients{Lambda: e.execDeps().Clients.Lambda, Invoker: e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: stubLister{}},
	}, recover.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: resumeOwner(t), SkipHealthcheck: true})
	if err != nil || rb.Status != model.OpRolledBack {
		t.Fatalf("rollback: %+v, %v", rb, err)
	}
	if v := e.aliasVersion(t, "b"); v != "1" {
		t.Fatalf("b serves %q after the rollback", v)
	}
	after := e.baselineOf(t, 2)
	if len(after.Functions) != 4 {
		t.Fatalf("baseline has %d functions", len(after.Functions))
	}
	for _, k := range []string{"a", "c", "d"} {
		if !snapEq(after.Functions[k], before.Functions[k]) {
			t.Fatalf("%s was not carried over as it was", k)
		}
	}
}

// A --function operation that was cut is resumed from its own package (Manifest.Scope): the plan and
// the close stay in the scope and the rest of the baseline is carried over.
func TestScopedDeployResumeKeepsTheScope(t *testing.T) {
	e := newEnv(t)
	e.fourFunctions()
	before := e.baselineOf(t, 1)
	h := e.uploadScoped(i64(1), pkgFn{key: "b", code: "code-b2"})
	e.blockHealth("b", "2")
	s, res, _ := execute(t, e, e.execInput(h, "x1"))
	if res.Status != model.OpBlocked {
		t.Fatalf("setup: %+v", res)
	}
	e.die(s)
	e.lam.SetInvokeHandler(e.names["b"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if err != nil || rep.Result != "SUCCEEDED" || rep.ClosedGeneration != 2 {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	after := e.baselineOf(t, 2)
	if len(after.Functions) != 4 || after.Functions["b"].AliasRouting["2"] != 1 {
		t.Fatalf("baseline: %d functions, b %+v", len(after.Functions), after.Functions["b"])
	}
	for _, k := range []string{"a", "c", "d"} {
		if !snapEq(after.Functions[k], before.Functions[k]) {
			t.Fatalf("%s was not carried over as it was", k)
		}
	}
}

// --function with the parallel executor (Input.Concurrency above 1): the scoped manifest has one lane, only that
// function is called (by any phase of the pool), the other three are untouched and the baseline carries them.
func TestScopedDeployRunsThroughTheParallelExecutorAndLeavesTheOthersUntouched(t *testing.T) {
	e := newEnv(t)
	e.fourFunctions()
	before := e.baselineOf(t, 1)
	revs := map[string]string{}
	for _, k := range []string{"a", "c", "d"} {
		revs[k] = e.revisionOf(t, k)
	}
	d := e.cbvDeps(cbvTraffic(0))
	pl := &pLambda{shaLambda: d.Clients.Lambda.(shaLambda)}
	var mu sync.Mutex
	called := map[string]bool{}
	pl.hook = func(method, function string) error {
		mu.Lock()
		called[function] = true
		mu.Unlock()
		return nil
	}
	d.Clients.Lambda, d.Clients.Reader = pl, pl
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		snap, err := e.observe(ctx, aliasName, targets)
		e.codes["b"] = "code-b2" // after the plan's observation the fixture knows the code AWS will have
		return snap, err
	}
	h := e.uploadScoped(i64(1), pkgFn{key: "b", code: "code-b2"})
	in := e.execInput(h, "x1")
	in.Strategy, in.Concurrency = deployer.RolloutStrategyDirect, 4
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("Execute: %v %+v", err, res)
	}
	if len(called) != 1 || !called[e.names["b"]] {
		t.Fatalf("mutating calls reached %v, want only %s", called, e.names["b"])
	}
	if e.aliasVersion(t, "b") != "2" {
		t.Fatalf("b serves %s", e.aliasVersion(t, "b"))
	}
	for k, rev := range revs {
		if got := e.revisionOf(t, k); got != rev || e.aliasVersion(t, k) != "1" || len(e.versionsOf(t, k)) != 1 {
			t.Fatalf("%s was touched (revision %s -> %s)", k, rev, got)
		}
	}
	after := e.baselineOf(t, 2)
	if len(after.Functions) != 4 {
		t.Fatalf("baseline has %d functions, want the 4", len(after.Functions))
	}
	for _, k := range []string{"a", "c", "d"} {
		if !snapEq(after.Functions[k], before.Functions[k]) {
			t.Fatalf("%s was not carried over as it was", k)
		}
	}
	for _, st := range e.steps(t, s.Op.SK[len("OP#"):]) {
		if st.Kind == model.StepDeleteFunction || (st.Function != "" && st.Function != e.names["b"] && st.Function != "b") {
			t.Fatalf("step %s of %q is outside the scope", st.Kind, st.Function)
		}
	}
}
