package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

func kinds(p *Plan) []model.StepKind {
	var out []model.StepKind
	for _, s := range p.Steps {
		out = append(out, s.Kind)
	}
	return out
}

func mustRun(t *testing.T, e *env, in Input) *Session {
	t.Helper()
	s, err := Run(t.Context(), e.deps(), in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	return s
}

func TestPlanCreateOnly(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	// "a" is unchanged; "b" is new.
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b"})
	s := mustRun(t, e, e.input(h, "x1"))
	if s.Disposition != DispositionProceed || s.Plan == nil || s.Lease == nil {
		t.Fatalf("session: %+v", s)
	}
	want := []model.StepKind{model.StepEnsureIAM, model.StepCreateFunction, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateService}
	got := kinds(s.Plan)
	// IAM has no role and HTTP API no desired: both are left out.
	want = slices.DeleteFunc(want, func(k model.StepKind) bool { return k == model.StepEnsureIAM })
	if !slices.Equal(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	if s.Plan.Info.New != 1 || s.Plan.Info.Unchanged != 1 {
		t.Fatalf("info = %+v", s.Plan.Info)
	}
	if s.Plan.Steps[0].Spec.Create == nil || s.Plan.Steps[0].Spec.Create.Code.ObjectVersion == "" {
		t.Fatalf("create spec lacks the pinned object version: %+v", s.Plan.Steps[0].Spec.Create)
	}
	if s.Op.Status != model.OpPending || s.Op.BaseGeneration != 1 || s.Op.PackageRef == "" {
		t.Fatalf("op = %+v", s.Op)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	if st.Availability != model.AvailabilityBusy || st.ActiveOperationID != s.Op.SK[len("OP#"):] {
		t.Fatalf("state = %+v", st)
	}
	if n := e.lam.CallCount("CreateFunction"); n != 1 { // only the fixture's
		t.Fatalf("CreateFunction calls = %d: the plan must not execute", n)
	}
}

func TestPlanMixed(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	cfg := baseConfig()
	cfg["timeout"] = set(30)
	h := e.uploadPkg(i64(1),
		pkgFn{key: "a", code: "code-a2"},             // code
		pkgFn{key: "b", code: "code-b", config: cfg}, // config
		pkgFn{key: "c", code: "code-c"})              // create
	s := mustRun(t, e, e.input(h, "x1"))
	got := kinds(s.Plan)
	want := []model.StepKind{
		model.StepCreateFunction, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, // c first
		model.StepUpdateCode, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage, // a
		model.StepUpdatePublishedConfig, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage, // b
		model.StepValidateService,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("steps = %v\nwant    %v", got, want)
	}
	i := s.Plan.Info
	if i.New != 1 || i.ChangedCode != 1 || i.ChangedConfig != 1 {
		t.Fatalf("info = %+v", i)
	}
	for _, st := range s.Plan.Steps {
		if st.Kind == model.StepPublishVersion && st.Function == "b" && st.Spec.Publish.Want.Settings.TimeoutSec != 30 {
			t.Fatalf("publish of b lacks the planned timeout: %+v", st.Spec.Publish)
		}
		if st.Kind == model.StepPublishVersion && st.Function == "a" && st.Spec.Publish.Baseline.EphemeralMB != 512 {
			t.Fatalf("publish of a lacks the full baseline: %+v", st.Spec.Publish.Baseline)
		}
	}
	rows, err := e.store.ListFunctions(t.Context(), rPK, s.Op.SK[len("OP#"):])
	if err != nil || len(rows) != 3 {
		t.Fatalf("function rows = %d, %v", len(rows), err)
	}
}

func TestPlanWithDelete(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.onboard()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRun(t, e, e.input(h, "x1"))
	got := kinds(s.Plan)
	n := len(got)
	if got[n-1] != model.StepDeleteFunction || got[n-2] != model.StepValidateService {
		t.Fatalf("delete must be last, after VALIDATE_SERVICE: %v", got)
	}
	if s.Plan.Info.Delete != 1 || s.Plan.Info.ChangedCode != 1 {
		t.Fatalf("info = %+v", s.Plan.Info)
	}
	del := s.Plan.Steps[n-1].Spec.Delete
	if del == nil || del.Name != rService+"-"+rStage+"-old" {
		t.Fatalf("delete spec = %+v", del)
	}
}

func TestTwoSimultaneousDeploysOneIsBusy(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	type out struct {
		s   *Session
		err error
	}
	res := make(chan out, 2)
	for _, id := range []string{"x1", "x2"} {
		go func() {
			s, err := Run(t.Context(), e.deps(), e.input(h, id))
			res <- out{s, err}
		}()
	}
	a, b := <-res, <-res
	winners, busy := 0, 0
	for _, o := range []out{a, b} {
		switch {
		case o.err == nil:
			winners++
			t.Cleanup(func() { o.s.Finish(nil) })
		case errors.Is(o.err, ErrBusy):
			busy++
		default:
			t.Fatalf("unexpected error: %v", o.err)
		}
	}
	if winners != 1 || busy != 1 {
		t.Fatalf("winners=%d busy=%d", winners, busy)
	}
}

func TestStalePackageStopsBeforeAnyEffect(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard() // generation 1
	before := e.ddb.Len()
	h := e.uploadPkg(i64(0), pkgFn{key: "a", code: "code-a2"}) // prepared before the onboarding left generation 1
	_, err := Run(t.Context(), e.deps(), e.input(h, "x1"))
	var stale *planner.StalePackageError
	if !errors.As(err, &stale) || stale.Base != 0 || stale.Current != 1 {
		t.Fatalf("err = %v", err)
	}
	if e.ddb.Len() != before {
		t.Fatalf("rows written before the stale check: %d -> %d", before, e.ddb.Len())
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	if st.Availability != model.AvailabilityAvailable {
		t.Fatalf("state = %+v", st)
	}

	in := e.input(h, "x2")
	in.Reauthorize = &Reauthorization{Actor: "role/platform", Reason: "hotfix"}
	s := mustRun(t, e, in)
	if s.Op.ReauthorizedBy != "role/platform" || s.Op.BaseGeneration != 1 {
		t.Fatalf("op = %+v", s.Op)
	}
	if s.Plan == nil {
		t.Fatal("no plan after reauthorize")
	}

	// LIMIT: Run only reauthorizes the NEW op it just created, so a second
	// reauthorization cannot happen through Run. The refusal belongs to
	// recover.Reauthorize (resume/R3 call it on an existing op); what is proven
	// here is that the op Run created carries the record and that the call refuses
	// to overwrite it once another deploy has closed.
	if err := e.store.Do(t.Context(), store.UpdateState(rPK, s.Lease.Fence(), []store.Change{store.Set("generation", int64(2))})); err != nil {
		t.Fatal(err)
	}
	_, err = recover.Reauthorize(t.Context(), e.store, recover.ReauthorizeInput{PK: rPK, OpID: s.Op.SK[len("OP#"):], Actor: "a", Reason: "again", Fence: s.Lease.Fence()})
	if !errors.Is(err, recover.ErrAuthorizationRecorded) {
		t.Fatalf("second reauthorization: %v", err)
	}
}

// TestPrepareWithoutStateOnboardThenDeployWithoutReauthorize is the mandatory
// test of the decision about generations: prepare finds no STATE and stores
// model.OnboardGeneration; the deploy onboards first and then needs no
// --reauthorize.
func TestPrepareWithoutStateOnboardThenDeployWithoutReauthorize(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	h := e.uploadPkg(i64(model.OnboardGeneration), pkgFn{key: "a", code: "code-a2"})
	if _, err := e.store.GetState(t.Context(), rPK); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("precondition: STATE exists: %v", err)
	}
	s := mustRun(t, e, e.input(h, "x1"))
	if s.Op.BaseGeneration != model.OnboardGeneration || s.Op.ReauthorizedBy != "" {
		t.Fatalf("op = %+v", s.Op)
	}
	if _, err := e.store.GetOp(t.Context(), rPK, store.OnboardOpID); err != nil {
		t.Fatalf("OP#op-0 missing: %v", err)
	}
	if s.Plan.Info.ChangedCode != 1 {
		t.Fatalf("info = %+v", s.Plan.Info)
	}
	if e.lam.CallCount("UpdateFunctionCode") != 0 {
		t.Fatal("the plan executed a step")
	}
}

func TestDriftBlocksBeforeWriting(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard()
	// Someone changes the function by hand: a new version with another memory
	// behind the live alias.
	ctx := t.Context()
	name := e.names["a"]
	if _, err := e.lam.UpdateFunctionConfiguration(ctx, &lambdaUpdate{FunctionName: ptr(name), MemorySize: ptr(int32(256))}); err != nil {
		t.Fatal(err)
	}
	pub, err := e.lam.PublishVersion(ctx, &lambdaPublish{FunctionName: ptr(name)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.UpdateAlias(ctx, &lambdaAliasUpdate{FunctionName: ptr(name), Name: ptr("live"), FunctionVersion: pub.Version}); err != nil {
		t.Fatal(err)
	}
	writes := func() int {
		n := 0
		for _, m := range []string{"UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion", "UpdateAlias", "CreateFunction", "DeleteFunction"} {
			n += e.lam.CallCount(m)
		}
		return n
	}
	w0 := writes()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	_, err = Run(ctx, e.deps(), e.input(h, "x1"))
	var blocked *BlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockDrift || !errors.Is(err, planner.ErrDrift) {
		t.Fatalf("err = %v", err)
	}
	if writes() != w0 {
		t.Fatal("AWS was written before the drift check")
	}
	st, _ := e.store.GetState(ctx, rPK)
	op, _ := e.store.GetOp(ctx, rPK, blocked.OpID)
	if st.Availability != model.AvailabilityBlocked || op.Status != model.OpBlocked || op.BlockReason != model.BlockDrift {
		t.Fatalf("state=%+v op=%+v", st, op)
	}
	if strings.Contains(err.Error(), rSecret) {
		t.Fatal("the error carries an env value")
	}
}

func TestPackageErrorsAreMapped(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard()
	_, err := Run(t.Context(), e.deps(), e.input(strings.Repeat("a", 64), "x1")) // nothing there
	var pe *PackageError
	if !errors.As(err, &pe) || pe.Reason != model.BlockArtifactUnavailable {
		t.Fatalf("missing package: %v", err)
	}

	// A manifest of a newer format.
	m := model.Manifest{Version: 99, Service: rService, Stage: rStage, Account: rAccount, Region: rRegion,
		Functions: map[string]model.ManifestFunction{"a": {Name: e.names["a"], ZipSHA256: pkgstore.SHA256Hex([]byte("z")), Config: baseConfig()}}}
	h, _ := pkgstore.ComputeHash(m)
	m.Hash = h
	f := m.Functions["a"]
	f.ZipKey = pkgstore.ZipKey(rService, rStage, h, "a")
	m.Functions["a"] = f
	if _, err := e.pkgs.Upload(t.Context(), m, map[string][]byte{"a": []byte("z")}); err != nil {
		t.Fatal(err)
	}
	_, err = Run(t.Context(), e.deps(), e.input(h, "x1"))
	if !errors.As(err, &pe) || pe.Reason != model.BlockIncompatibleExecutor || !errors.Is(err, pkgstore.ErrManifestVersion) {
		t.Fatalf("future manifest: %v", err)
	}
	if e.ddb.Len() != 2 { // STATE and OP#op-0 of the onboarding only
		t.Fatalf("rows = %d: a package error must write nothing", e.ddb.Len())
	}
}

func TestRequestIdempotency(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.input(h, "x1")
	in.RequestID = "run-1-svc-dev"
	s := mustRun(t, e, in)

	// A re-run while the first one lives: busy, names the run.
	in2 := e.input(h, "x2")
	in2.RequestID = in.RequestID
	_, err := Run(t.Context(), e.deps(), in2)
	var busy *BusyError
	if !errors.As(err, &busy) || busy.RunID != "4821/1" {
		t.Fatalf("re-run: %v", err)
	}

	// The same id with another package.
	h2 := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a3"})
	in3 := e.input(h2, "x3")
	in3.RequestID = in.RequestID
	if _, err = Run(t.Context(), e.deps(), in3); !errors.Is(err, ErrPackageMismatch) {
		t.Fatalf("other package: %v", err)
	}

	// The holder dies: its lease expires and the re-run is a resume (not mine).
	s.Finish(nil)
	e.clk.Advance(store.LeaseDuration + 1)
	r, err := Run(t.Context(), e.deps(), in2)
	if err != nil || r.Disposition != DispositionResume || r.Lease != nil {
		t.Fatalf("resume: %+v %v", r, err)
	}
	r.Finish(nil)

	// The operation closes: the re-run only reports it.
	opID := s.Op.SK[len("OP#"):]
	op, _ := e.store.GetOp(t.Context(), rPK, opID)
	if err := e.store.Do(t.Context(), store.UpdateRow(model.Key{PK: rPK, SK: model.OpSK(opID)}, op.Revision, []store.Change{store.Set("status", model.OpSucceeded)})); err != nil {
		t.Fatal(err)
	}
	r, err = Run(t.Context(), e.deps(), in2)
	if err != nil || r.Disposition != DispositionDone || r.Op.Status != model.OpSucceeded {
		t.Fatalf("done: %+v %v", r, err)
	}
	r.Finish(nil)
}

func TestSSMReferencesAreResolvedInMemoryOnly(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["environment"] = set(map[string]string{"API_KEY": "ssm:/svc/key"})
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a", config: cfg})
	d := e.deps()
	d.ResolveEnv = func(_ context.Context, env map[string]string) error {
		for k, v := range env {
			if strings.HasPrefix(v, "ssm:") {
				env[k] = rSecret + "-resolved"
			}
		}
		return nil
	}
	s, err := Run(t.Context(), d, e.input(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finish(nil)
	var got string
	for _, st := range s.Plan.Steps {
		if st.Spec.Settings != nil {
			got = st.Spec.Settings.Settings.Env["API_KEY"]
		}
	}
	if got != rSecret+"-resolved" {
		t.Fatalf("env in the plan = %q", got)
	}
	if v := s.Manifest.Functions["a"].Config["environment"].Value; strings.Contains(fmt.Sprint(v), rSecret) {
		t.Fatal("the manifest kept in the session holds the resolved value")
	}
	if strings.Contains(s.Plan.Summary(), rSecret) {
		t.Fatal("Summary prints a value")
	}
}
