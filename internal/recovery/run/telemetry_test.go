package run

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func TestSpansRunPlanTree(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.seedService()
	cfg := baseConfig()
	cfg["environment"] = set(map[string]string{"API_KEY": rSecret + "-new"})
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg}, pkgFn{key: "b", code: "code-b"})
	in := e.input(h, "x1")
	in.RequestID = "req-1"
	s, err := Run(ctx, e.deps(), in)
	if err != nil {
		t.Fatal(err)
	}
	if s.Op.TraceParent == "" || s.Op.TraceParent != telemetry.TraceParent(s.Ctx) {
		t.Fatalf("Op.TraceParent = %q, run span = %q", s.Op.TraceParent, telemetry.TraceParent(s.Ctx))
	}
	// The plan holds resolved values in memory and must print none.
	if strings.Contains(s.Plan.Summary(), rSecret) {
		t.Fatal("Plan.Summary prints an env value")
	}
	s.Finish(nil)

	runSpan := rec.One(t, telemetry.SpanRun)
	plan := rec.One(t, telemetry.SpanPlan)
	if plan.ParentID != runSpan.SpanID {
		t.Fatal("recovery.plan is not a child of recovery.run")
	}
	runSpan.RequireAttr(t, string(telemetry.AttrDeployCommand), "deploy")
	runSpan.RequireAttr(t, string(telemetry.AttrDeployRequestResolution), "new")
	runSpan.RequireAttr(t, string(telemetry.AttrDeployResumed), false)
	for k, want := range map[string]int64{
		string(telemetry.AttrPlanFunctionsNew): 1, string(telemetry.AttrPlanFunctionsChangedCode): 1,
		string(telemetry.AttrPlanFunctionsChangedConfig): 1, string(telemetry.AttrPlanFunctionsDelete): 1,
		string(telemetry.AttrPlanFunctionsUnchanged): 0, string(telemetry.AttrPlanIAMRemovals): 0,
	} {
		plan.RequireAttr(t, k, want)
	}
	plan.RequireAttr(t, string(telemetry.AttrPlanDriftDetected), false)
	// The tree: run > package.fetch, lease.acquire, observe, plan.
	names := map[string]bool{}
	for _, c := range rec.Children(runSpan) {
		names[c.Name] = true
	}
	for _, want := range []telemetry.SpanName{telemetry.SpanPackageFetch, telemetry.SpanLeaseAcquire, telemetry.SpanObserve, telemetry.SpanPlan} {
		if !names[want.String()] {
			t.Errorf("recovery.run has no %s child (has %v)", want, names)
		}
	}
	acq := rec.One(t, telemetry.SpanLeaseAcquire)
	acq.RequireAttr(t, string(telemetry.AttrLeaseOutcome), "acquired")
	telemetrytest.AssertNoValue(t, rec, rSecret, "exec-x1", "x1")
}

func TestSpansDriftBlockCarriesErrorClassAndEvents(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard()
	name := e.names["a"]
	e.lam.UpdateFunctionConfiguration(t.Context(), &lambdaUpdate{FunctionName: ptr(name), MemorySize: ptr(int32(256))})
	pub, _ := e.lam.PublishVersion(t.Context(), &lambdaPublish{FunctionName: ptr(name)})
	e.lam.UpdateAlias(t.Context(), &lambdaAliasUpdate{FunctionName: ptr(name), Name: ptr("live"), FunctionVersion: pub.Version})
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	_, err := Run(ctx, e.deps(), e.input(h, "x1"))
	if !errors.Is(err, planner.ErrDrift) {
		t.Fatalf("err = %v", err)
	}
	runSpan := rec.One(t, telemetry.SpanRun)
	plan := rec.One(t, telemetry.SpanPlan)
	plan.RequireError(t, telemetry.ClassConflict)
	plan.RequireAttr(t, string(telemetry.AttrPlanDriftDetected), true)
	plan.RequireAttr(t, string(telemetry.AttrPlanDriftFunctions), "a")
	if len(plan.EventsNamed(telemetry.EventDriftDetected)) != 1 {
		t.Fatalf("drift.detected events = %d", len(plan.EventsNamed(telemetry.EventDriftDetected)))
	}
	runSpan.RequireAttr(t, string(telemetry.AttrDeployOutcome), "blocked")
	runSpan.RequireAttr(t, string(telemetry.AttrDeployBlockReason), string(model.BlockDrift))
	if len(runSpan.EventsNamed(telemetry.EventBlocked)) != 1 {
		t.Fatal("no blocked event on recovery.run")
	}
	telemetrytest.AssertNoValue(t, rec, rSecret)
}

func TestSpansBusyAndPackageErrorsCarryTheClass(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(ctx, e.deps(), e.input(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, e.deps(), e.input(h, "x2")); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v", err)
	}
	s.Finish(nil)
	if _, err := Run(ctx, e.deps(), e.input(strings.Repeat("b", 64), "x3")); !errors.Is(err, ErrPackage) {
		t.Fatalf("err = %v", err)
	}
	for _, r := range rec.Named(telemetry.SpanRun) {
		switch r.String(string(telemetry.AttrDeployOutcome)) {
		case "busy":
			r.RequireError(t, telemetry.ClassConflict)
		case "failed":
			r.RequireError(t, telemetry.ClassNotFound)
			r.RequireAttr(t, string(telemetry.AttrDeployBlockReason), string(model.BlockArtifactUnavailable))
		}
	}
}
