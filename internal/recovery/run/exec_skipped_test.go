package run

import (
	"context"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
)

// uploadSkipping is `prepare` of a service whose PKL disables the functions in skipped for the
// stage: they are not in the package, the manifest lists them.
func (e *env) uploadSkipping(base *int64, skipped []string, fns ...pkgFn) string {
	e.t.Helper()
	m := model.Manifest{Version: model.ManifestVersion, Service: rService, Stage: rStage, Account: rAccount, Region: rRegion,
		Skipped: skipped, Functions: map[string]model.ManifestFunction{}, BaseGeneration: base}
	zips := map[string][]byte{}
	for _, f := range fns {
		zips[f.key] = []byte(f.code)
		m.Functions[f.key] = model.ManifestFunction{Name: rService + "-" + rStage + "-" + f.key, ZipSHA256: pkgstore.SHA256Hex(zips[f.key]), Config: baseConfig()}
	}
	h, err := pkgstore.ComputeHash(m)
	if err != nil {
		e.t.Fatal(err)
	}
	m.Hash = h
	for k, f := range m.Functions {
		f.ZipKey = pkgstore.ZipKey(rService, rStage, h, k)
		m.Functions[k] = f
	}
	if _, err := e.pkgs.Upload(e.t.Context(), m, zips); err != nil {
		e.t.Fatalf("upload: %v", err)
	}
	return h
}

// A function the stage disables (not in the package, listed as skipped) that already exists in AWS is
// not touched, not deleted and not read as drift, now or in the next deploy; its baseline entry is carried over.
func TestSkippedFunctionIsUntouchedNotDeletedAndNotDrift(t *testing.T) {
	e := newEnv(t)
	e.fourFunctions()
	before := e.baselineOf(t, 1)
	var observed []string
	d := e.execDeps()
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		for _, tg := range targets {
			observed = append(observed, tg.Key)
		}
		snap, err := e.observe(ctx, aliasName, targets)
		e.codes["b"] = "code-b2"
		return snap, err
	}
	e.extraVersions(t, "d", 1) // d changes by hand: it is out of sight, so it is not drift
	revD, versionsD := e.revisionOf(t, "d"), len(e.versionsOf(t, "d"))
	h := e.uploadSkipping(i64(1), []string{"d"}, pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b2"}, pkgFn{key: "c", code: "code-c"})
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("Execute: %v %+v", err, res)
	}
	for _, k := range observed {
		if k == "d" {
			t.Fatalf("observed %v: d is disabled for the stage", observed)
		}
	}
	for _, st := range e.steps(t, s.Op.SK[len("OP#"):]) {
		if st.Kind == model.StepDeleteFunction || st.Function == e.names["d"] || st.Function == "d" {
			t.Fatalf("step %s of %q: a disabled function must not be planned", st.Kind, st.Function)
		}
	}
	rows, err := e.store.ListFunctions(t.Context(), rPK, s.Op.SK[len("OP#"):])
	if err != nil || len(rows) != 3 {
		t.Fatalf("FUNCTION rows %d err %v, want a, b, c", len(rows), err)
	}
	if e.revisionOf(t, "d") != revD || len(e.versionsOf(t, "d")) != versionsD {
		t.Fatal("d was touched")
	}
	if e.aliasVersion(t, "d") != "1" {
		t.Fatalf("d alias moved to %s", e.aliasVersion(t, "d"))
	}
	after := e.baselineOf(t, 2)
	if !snapEq(after.Functions["d"], before.Functions["d"]) {
		t.Fatalf("d was not carried over as it was:\n%+v\n%+v", after.Functions["d"], before.Functions["d"])
	}

	// The next deploy of the same stage: no drift, no deletion.
	d2 := e.execDeps()
	d2.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		snap, err := e.observe(ctx, aliasName, targets)
		e.codes["a"] = "code-a2"
		return snap, err
	}
	h2 := e.uploadSkipping(i64(2), []string{"d"}, pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"}, pkgFn{key: "c", code: "code-c"})
	s2, err := Run(t.Context(), d2, e.execInput(h2, "x2"))
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	t.Cleanup(func() { s2.Finish(nil) })
	res2, err := s2.Execute()
	if err != nil || res2.Status != model.OpSucceeded {
		t.Fatalf("second deploy: %v %+v", err, res2)
	}
	for _, st := range e.steps(t, s2.Op.SK[len("OP#"):]) {
		if st.Kind == model.StepDeleteFunction {
			t.Fatalf("second deploy deleted %q", st.Function)
		}
	}
	if len(e.baselineOf(t, 3).Functions) != 4 {
		t.Fatal("the baseline lost the disabled function")
	}
}
