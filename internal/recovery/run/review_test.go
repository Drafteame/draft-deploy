package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/iam"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

// --- required clients (finding 2) -------------------------------------------

func TestPlanNeedsTheClientsOfItsSteps(t *testing.T) {
	events := set([]map[string]any{{"schedule": map[string]any{"name": "n", "rate": "rate(1 minute)"}}})
	cases := []struct {
		name   string
		kind   model.StepKind
		client string
		cut    func(*Clients)
		input  func(*Input)
		cfg    bool // the function declares events
		del    bool // the package drops a function
	}{
		{name: "alias without invoker", kind: model.StepPreflight, client: "Lambda invoker", cut: func(c *Clients) { c.Invoker = nil }},
		{name: "alias without cloudwatch", kind: model.StepPreflight, client: "CloudWatch", cut: func(c *Clients) { c.Metrics = nil }},
		{name: "http api", kind: model.StepReconcileHTTPAPI, client: "HTTP API", cut: func(c *Clients) { c.API = nil },
			input: func(in *Input) {
				in.HTTPAPI = &httpapisteps.ReconcileInput{Desired: apiv2.Desired{Name: "x"}, Revision: "r"}
			}},
		{name: "http api permissions", kind: model.StepReconcileHTTPAPI, client: "HTTP API Lambda permissions", cut: func(c *Clients) { c.APIPerms = nil },
			input: func(in *Input) {
				in.HTTPAPI = &httpapisteps.ReconcileInput{Desired: apiv2.Desired{Name: "x"}, Revision: "r"}
			}},
		{name: "triggers lambda", kind: model.StepSyncTriggers, client: "Lambda triggers", cut: func(c *Clients) { c.Triggers = nil }, cfg: true},
		{name: "triggers eventbridge", kind: model.StepSyncTriggers, client: "EventBridge", cut: func(c *Clients) { c.EventBridge = nil }, cfg: true},
		{name: "triggers permissions", kind: model.StepSyncTriggers, client: "Lambda permissions", cut: func(c *Clients) { c.Permissions = nil }, cfg: true},
		{name: "delete without alias lister", kind: model.StepDeleteFunction, client: "Lambda alias lister", cut: func(c *Clients) { c.Aliases = nil }, del: true},
		{name: "delete without trigger lister", kind: model.StepDeleteFunction, client: "Lambda trigger lister", cut: func(c *Clients) { c.Lifecycle = nil }, del: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.serverlessFn("old", "code-old")
			e.seedService()
			cfg := baseConfig()
			if tc.cfg {
				cfg["events"] = events
			}
			fns := []pkgFn{{key: "a", code: "code-a2", config: cfg}}
			if !tc.del {
				fns = append(fns, pkgFn{key: "old", code: "code-old"})
			}
			h := e.uploadPkg(i64(1), fns...)
			d := e.deps()
			tc.cut(&d.Clients)
			in := e.input(h, "x1")
			if tc.input != nil {
				tc.input(&in)
			}
			_, err := Run(t.Context(), d, in)
			var miss *MissingClientError
			if !errors.As(err, &miss) || miss.Kind != tc.kind || miss.Client != tc.client || !errors.Is(err, ErrInvalidInput) || !errors.Is(err, ErrBlocked) {
				t.Fatalf("err = %v", err)
			}
			st, _ := e.store.GetState(t.Context(), rPK)
			rows, _ := e.store.ListFunctions(t.Context(), rPK, st.ActiveOperationID)
			if st.Availability != model.AvailabilityBlocked || len(rows) != 0 {
				t.Fatalf("state=%+v function rows=%d: the check must run before anything else is written", st, len(rows))
			}
		})
	}
	// With every client the same plans work.
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: func() map[string]model.ManifestField { c := baseConfig(); c["events"] = events; return c }()})
	in := e.input(h, "x1")
	in.HTTPAPI = &httpapisteps.ReconcileInput{Desired: apiv2.Desired{Name: "x"}, Revision: "r"}
	s := mustRun(t, e, in)
	if !slices.Contains(kinds(s.Plan), model.StepReconcileHTTPAPI) || !slices.Contains(kinds(s.Plan), model.StepSyncTriggers) {
		t.Fatalf("steps = %v", kinds(s.Plan))
	}
}

// --- order of async/provisioned for a created function (finding 3) -----------

func TestAliasDependentFieldsOfACreatedFunctionMustFollowTheAlias(t *testing.T) {
	fns := map[string]planner.ClassifyFunction{
		"new": {Key: "new", Class: model.ClassCreate}, "old": {Key: "old", Class: model.ClassCodeOnly},
	}
	step := func(kind model.StepKind, fn, field string) PlanStep {
		return PlanStep{Kind: kind, Function: fn, Field: field}
	}
	for _, field := range []string{planner.ClassifyFieldAsync, planner.ClassifyFieldProvisioned} {
		bad := []PlanStep{
			step(model.StepCreateFunction, "new", ""),
			{Index: 2, Kind: model.StepUpdateUnpublishedField, Function: "new", Field: field}, // before the alias exists
			step(model.StepPublishVersion, "new", ""), step(model.StepUpdateAlias, "new", ""),
		}
		err := checkAliasOrder(bad, fns)
		if !errors.Is(err, ErrInvalidPlanOrder) {
			t.Fatalf("%s before UPDATE_ALIAS: %v", field, err)
		}
		good := []PlanStep{
			step(model.StepCreateFunction, "new", ""), step(model.StepPublishVersion, "new", ""), step(model.StepUpdateAlias, "new", ""),
			step(model.StepUpdateUnpublishedField, "new", field),
			// an existing function already has its alias
			step(model.StepUpdateUnpublishedField, "old", field),
		}
		if err := checkAliasOrder(good, fns); err != nil {
			t.Fatalf("%s after the alias: %v", field, err)
		}
	}
	// reserved concurrency and tags do not use the alias.
	ok := []PlanStep{step(model.StepCreateFunction, "new", ""), step(model.StepUpdateUnpublishedField, "new", planner.ClassifyFieldReserved), step(model.StepUpdateUnpublishedField, "new", planner.ClassifyFieldTags)}
	if err := checkAliasOrder(ok, fns); err != nil {
		t.Fatal(err)
	}
}

// --- RemoveStale (finding 5) --------------------------------------------------

func TestPlanHasRemoveStaleAfterDeleteAndValidation(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.seedService()
	cfg := baseConfig()
	cfg["events"] = set([]map[string]any{{"schedule": map[string]any{"name": "n", "rate": "rate(1 minute)"}}})
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	s := mustRun(t, e, e.input(h, "x1"))
	idx := func(pred func(PlanStep) bool) int { return slices.IndexFunc(s.Plan.Steps, pred) }
	apply := idx(func(p PlanStep) bool { return p.Kind == model.StepSyncTriggers && !p.Spec.RemoveStale })
	validate := idx(func(p PlanStep) bool { return p.Kind == model.StepValidateService })
	del := idx(func(p PlanStep) bool { return p.Kind == model.StepDeleteFunction })
	stale := idx(func(p PlanStep) bool { return p.Spec.RemoveStale })
	if apply < 0 || validate < 0 || del < 0 || stale < 0 {
		t.Fatalf("plan:\n%s", s.Plan.Summary())
	}
	if !(apply < validate && validate < del && del < stale) {
		t.Fatalf("want sync < validate < delete < remove-stale:\n%s", s.Plan.Summary())
	}
	last := s.Plan.Steps[len(s.Plan.Steps)-1]
	if !last.Spec.RemoveStale || last.Spec.Triggers == nil || last.Kind != model.StepSyncTriggers {
		t.Fatalf("last step = %+v", last)
	}
	for i, st := range s.Plan.Steps {
		if st.Index != int64(i+1) {
			t.Fatalf("Index of step %d = %d", i, st.Index)
		}
	}
}

// --- the Guard reaches every destination (finding 5) ------------------------------

var errGuard = errors.New("test guard: refused")

// countingGuard passes the first (failFrom-1) calls and refuses the rest.
type countingGuard struct {
	n        atomic.Int32
	failFrom int32
}

func (g *countingGuard) Guard() error {
	if g.n.Add(1) >= g.failFrom {
		return errGuard
	}
	return nil
}

type recIAM struct {
	stubIAM
	creates atomic.Int32
}

func (r *recIAM) GetRole(context.Context, string) (resources.Role, error) {
	return resources.Role{}, resources.ErrNotFound
}

func (r *recIAM) CreateRole(context.Context, string, []string, string, map[string]string) (resources.Role, error) {
	r.creates.Add(1)
	return resources.Role{}, nil
}

type recEB struct {
	stubEB
	puts atomic.Int32
}

func (r *recEB) PutRule(context.Context, *eventbridge.PutRuleInput, ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error) {
	r.puts.Add(1)
	return &eventbridge.PutRuleOutput{RuleArn: aws.String("arn:aws:events:r:1:rule/x")}, nil
}

func (r *recEB) PutTargets(context.Context, *eventbridge.PutTargetsInput, ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error) {
	r.puts.Add(1)
	return &eventbridge.PutTargetsOutput{}, nil
}

type recPerm struct {
	stubPerm
	adds atomic.Int32
}

func (r *recPerm) GetPolicy(context.Context, *lambda.GetPolicyInput, ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	return nil, &lambdatypes.ResourceNotFoundException{}
}

func (r *recPerm) AddPermission(context.Context, *lambda.AddPermissionInput, ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	r.adds.Add(1)
	return &lambda.AddPermissionOutput{}, nil
}

// guardedKit builds a Kit for the session's operation with g as the lease guard.
func guardedKit(t *testing.T, e *env, s *Session, c Clients, g *countingGuard) *Kit {
	t.Helper()
	k, err := newKit(t.Context(), kitInput{
		pk: s.PK, opID: s.Op.SK[len("OP#"):], execID: "guard-test", lease: s.Lease, store: e.store, clients: c,
		clock: storeClock{s: e.store, sleep: e.clk.Sleep}, observed: s.Observed, guard: g.Guard,
	})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func guardSession(t *testing.T) (*env, *Session) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRun(t, e, e.input(h, "x1"))
	s.renewer.Stop()
	return e, s
}

func TestGuardReachesX3(t *testing.T) {
	e, s := guardSession(t)
	g := &countingGuard{failFrom: 1}
	k := guardedKit(t, e, s, e.allClients(), g)
	var code *PlanStep
	for i := range s.Plan.Steps {
		if s.Plan.Steps[i].Spec.Code != nil {
			code = &s.Plan.Steps[i]
		}
	}
	before := e.lam.CallCount("UpdateFunctionCode")
	if _, err := k.Revisions.UpdateCode(t.Context(), *code.Spec.Code); !errors.Is(err, errGuard) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount("UpdateFunctionCode") != before {
		t.Fatal("Lambda called past the guard")
	}
}

func TestGuardReachesX8IAM(t *testing.T) {
	e, s := guardSession(t)
	c := e.allClients()
	rec := &recIAM{}
	c.IAM = rec
	k := guardedKit(t, e, s, c, &countingGuard{failFrom: 1})
	_, err := k.IAM.EnsureIAM(t.Context(), iam.EnsureInput{
		Service: rService, Stage: rStage, Role: config.ResourceSpec{Name: "role", ManagedBy: config.ManagedBy}, Trust: []string{"lambda.amazonaws.com"},
	})
	if !errors.Is(err, errGuard) || rec.creates.Load() != 0 {
		t.Fatalf("err = %v, CreateRole calls = %d", err, rec.creates.Load())
	}
}

func TestGuardReachesX5Delete(t *testing.T) {
	e, s := guardSession(t)
	opID := s.Op.SK[len("OP#"):]
	// The ledger the delete gate asks for: a passed service validation.
	if err := s.Lease.Transact(t.Context(), store.Create(model.Step{
		Key: model.Key{PK: s.PK, SK: model.StepSK(opID, 1)}, Kind: model.StepValidateService, Status: model.StepConfirmed,
		Desired: "{}", ExecutionID: "e", LeaseEpoch: s.Lease.Epoch, Result: `{"healthcheck":"passed"}`, Revision: 1,
	})); err != nil {
		t.Fatal(err)
	}
	k := guardedKit(t, e, s, e.allClients(), &countingGuard{failFrom: 1})
	before := e.lam.CallCount("DeleteFunction")
	_, err := k.Lifecycle.DeleteFunction(t.Context(), lifecycle.DeleteInput{Name: e.names["old"], Mode: lifecycle.DeleteAfterValidation})
	if !errors.Is(err, errGuard) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount("DeleteFunction") != before {
		t.Fatal("DeleteFunction called past the guard")
	}
}

// TestGuardReachesX8TriggersAndPermissions: the triggers step guards PutRule,
// PutTargets and its own AddPermission call (guards 1-3); the guard of the
// permissions writer is the fourth. Refusing from the fourth proves that the
// writer got the lease guard and not a no-op.
func TestGuardReachesX8TriggersAndPermissions(t *testing.T) {
	for _, tc := range []struct {
		failFrom int32
		wantPuts int32
		wantAdds int32
	}{{1, 0, 0}, {2, 1, 0}, {3, 2, 0}, {4, 2, 0}} {
		e, s := guardSession(t) // a failed step blocks the next one of the same ledger
		eb, perm := &recEB{}, &recPerm{}
		c := e.allClients()
		c.EventBridge, c.Permissions = eb, perm
		k := guardedKit(t, e, s, c, &countingGuard{failFrom: tc.failFrom})
		_, err := k.Triggers.Sync(t.Context(), triggers.SyncInput{
			Function: e.names["a"], Alias: "live", AliasARN: "arn:aws:lambda:us-east-1:1:function:x:live",
			Events: []map[string]any{{"schedule": map[string]any{"name": fmt.Sprint(tc.failFrom), "rate": "rate(1 minute)"}}},
		})
		if !errors.Is(err, errGuard) || eb.puts.Load() != tc.wantPuts || perm.adds.Load() != tc.wantAdds {
			t.Fatalf("failFrom %d: err=%v puts=%d adds=%d, want puts=%d adds=%d", tc.failFrom, err, eb.puts.Load(), perm.adds.Load(), tc.wantPuts, tc.wantAdds)
		}
	}
}

// --- dbInfo, Done outcomes, Orphan -------------------------------------------------

func TestDBInfoOwnWriteImpliesConditionFailed(t *testing.T) {
	got := dbInfo(store.WriteInfo{OwnReplay: true, Items: 3}, nil)
	if !got.OwnWrite || !got.ConditionFailed || got.TransactionItems != 3 {
		t.Fatalf("own replay: %+v", got)
	}
	if got := dbInfo(store.WriteInfo{Items: 2}, nil); got.ConditionFailed || got.OwnWrite {
		t.Fatalf("plain success: %+v", got)
	}
	if got := dbInfo(store.WriteInfo{Items: 1}, store.ErrConditionFailed); !got.ConditionFailed || got.OwnWrite {
		t.Fatalf("lost race: %+v", got)
	}
}

func TestDoneOutcomeOfEveryFinalStatus(t *testing.T) {
	for status, want := range map[model.OpStatus]telemetry.Outcome{
		model.OpSucceeded: telemetry.OutcomeClosed, model.OpAdopted: telemetry.OutcomeCanceled,
		model.OpRolledBack: telemetry.OutcomeRolledBack, model.OpCancelled: telemetry.OutcomeCanceled,
	} {
		t.Run(string(status), func(t *testing.T) {
			rec, ctx := telemetrytest.NewRecorder(t)
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
			in := e.input(h, "x1")
			in.RequestID = "req-" + string(status)
			s, err := Run(ctx, e.deps(), in)
			if err != nil {
				t.Fatal(err)
			}
			opID := s.Op.SK[len("OP#"):]
			s.Finish(nil)
			if err := e.store.Do(ctx, store.UpdateRow(model.Key{PK: rPK, SK: model.OpSK(opID)}, s.Op.Revision, []store.Change{store.Set("status", status)})); err != nil {
				t.Fatal(err)
			}
			in.Owner = e.owner("x2")
			r, err := Run(ctx, e.deps(), in)
			if err != nil || r.Disposition != DispositionDone || r.Op.Status != status {
				t.Fatalf("%+v %v", r, err)
			}
			r.Finish(nil)
			var outcomes []string
			for _, sp := range rec.Named(telemetry.SpanRun) {
				outcomes = append(outcomes, sp.String(string(telemetry.AttrDeployOutcome)))
			}
			if !slices.Contains(outcomes, string(want)) {
				t.Fatalf("outcomes %v lack %q", outcomes, want)
			}
		})
	}
}

func TestOrphanRequestReusesItsOperationID(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.input(h, "x1")
	in.RequestID = "req-orphan"
	// A request registered whose OP was never created.
	if err := e.store.Do(t.Context(), store.CreateRequestWrite(rPK, store.RequestHash(in.RequestID), "op-orphaned")); err != nil {
		t.Fatal(err)
	}
	s := mustRun(t, e, in)
	if s.Resolution.Class != store.RequestOrphan || s.Op.SK != model.OpSK("op-orphaned") || s.Disposition != DispositionProceed {
		t.Fatalf("class=%v op=%s disposition=%v", s.Resolution.Class, s.Op.SK, s.Disposition)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	if st.ActiveOperationID != "op-orphaned" {
		t.Fatalf("state = %+v", st)
	}
}

// --- the races (finding 5) ---------------------------------------------------------

// TestSimultaneousDeploysBothReadStateBeforeAnyAcquires: with a barrier both runs
// read STATE as AVAILABLE before either reserves, so the loser can only be stopped
// by the CONDITIONAL write (not by seeing BUSY).
func TestSimultaneousDeploysBothReadStateBeforeAnyAcquires(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.flaky.barrier(2)
	type out struct {
		s   *Session
		err error
	}
	res := make(chan out, 2)
	for _, id := range []string{"x1", "x2"} {
		go func() {
			s, err := Run(ctx, e.deps(), e.input(h, id))
			res <- out{s, err}
		}()
	}
	a, b := <-res, <-res
	var winners, busy int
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
	if winners != 1 || busy != 1 || !e.flaky.barrierHit() || e.flaky.barrierArrivals() != 2 {
		t.Fatalf("winners=%d busy=%d barrier=%v arrivals=%d", winners, busy, e.flaky.barrierHit(), e.flaky.barrierArrivals())
	}
	// The loser was stopped BY the reservation transaction (its condition failed),
	// not by a pre-check that saw BUSY: its lease.acquire span says busy and its
	// write was refused by a failed condition.
	var acquired, refused int
	for _, sp := range rec.Named(telemetry.SpanLeaseAcquire) {
		switch sp.String(string(telemetry.AttrLeaseOutcome)) {
		case "acquired":
			acquired++
		case "busy":
			refused++
			sp.RequireError(t, telemetry.ClassConflict)
			sp.RequireAttr(t, "db.condition_failed", true)
		}
	}
	if acquired != 1 || refused != 1 {
		t.Fatalf("lease.acquire spans: acquired=%d busy=%d", acquired, refused)
	}
}

// TestGenerationMovedBetweenReadAndReserveIsStale: a deploy closes after this run
// read STATE; the reservation fails its generation condition and the error is the
// typed stale package, not a generic one.
func TestGenerationMovedBetweenReadAndReserveIsStale(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.flaky.afterStateRead(func() {
		st, _ := e.store.GetState(context.Background(), rPK)
		if err := e.store.Do(context.Background(), store.UpdateState(rPK, store.Fence{Owner: st.LeaseOwner, Epoch: st.LeaseEpoch}, []store.Change{store.Set("generation", int64(2))})); err != nil {
			t.Error(err)
		}
	})
	_, err := Run(t.Context(), e.deps(), e.input(h, "x1"))
	var stale *planner.StalePackageError
	if !errors.As(err, &stale) || stale.Current != 2 || stale.Base != 1 {
		t.Fatalf("err = %v", err)
	}
}

// --- the run links to the first one (finding 5) ----------------------------------------

func TestSecondRunLinksToTheFirstAndKeepsItsTraceParent(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.input(h, "x1")
	in.RequestID = "req-link"
	s1, err := Run(ctx, e.deps(), in)
	if err != nil {
		t.Fatal(err)
	}
	first := s1.Op.TraceParent
	if first == "" {
		t.Fatal("the first run stored no TraceParent")
	}
	s1.Finish(nil)
	e.clk.Advance(store.LeaseDuration + 1) // the first process died
	in.Owner = e.owner("x2")
	s2, err := Run(ctx, e.deps(), in)
	if err != nil || s2.Disposition != DispositionResume {
		t.Fatalf("%+v %v", s2, err)
	}
	if s2.Op.TraceParent != first {
		t.Fatalf("TraceParent changed: %q -> %q", first, s2.Op.TraceParent)
	}
	s2.Finish(nil)
	runs := rec.Named(telemetry.SpanRun)
	if len(runs) != 2 {
		t.Fatalf("runs = %d", len(runs))
	}
	var linked int
	for _, r := range runs {
		for _, l := range r.Links {
			if want, ok := telemetry.LinkFromTraceParent(first); ok && l.SpanContext.TraceID() == want.SpanContext.TraceID() && l.SpanContext.SpanID() == want.SpanContext.SpanID() {
				linked++
				r.RequireAttr(t, string(telemetry.AttrDeployResumed), true)
			}
		}
	}
	if linked != 1 {
		t.Fatalf("runs linked to the first one: %d", linked)
	}
}

// TestBuildPlanRefusesAsyncBeforeTheAliasOfACreatedFunction reproduces the order
// bug of L2 (async invoke of a CREATE function before UPDATE_ALIAS) through
// buildPlan, so the defensive check is wired and not only correct in isolation.
func TestBuildPlanRefusesAsyncBeforeTheAliasOfACreatedFunction(t *testing.T) {
	cfg := baseConfig()
	cfg["asyncInvoke"] = set(map[string]string{"maxRetryAttempts": "1"})
	zip := []byte("z")
	m := model.ManifestFunction{Name: "svc-dev-new", ZipSHA256: pkgstoreSHA(zip), Config: cfg}
	f := planner.ClassifyFunction{Key: "new", Name: m.Name, Class: model.ClassCreate, OutOfVersionFields: []string{planner.ClassifyFieldAsync}}
	mk := func(steps ...planner.ClassifyStep) planInput {
		return planInput{
			in: Input{Alias: "live", Account: rAccount, Region: rRegion}, d: Deps{Bucket: rBucket},
			manifest: model.Manifest{Functions: map[string]model.ManifestFunction{"new": m}},
			pkg:      pkgWithZip("new"), class: planner.ClassifyResult{Functions: []planner.ClassifyFunction{f}, Steps: steps},
			rt: newRuntimeSteps(),
		}
	}
	cs := func(kind model.StepKind, field string) planner.ClassifyStep {
		return planner.ClassifyStep{Kind: kind, Function: "new", Field: field}
	}
	_, err := buildPlan(mk(cs(model.StepCreateFunction, ""), cs(model.StepUpdateUnpublishedField, planner.ClassifyFieldAsync), cs(model.StepPublishVersion, ""), cs(model.StepUpdateAlias, "")))
	if !errors.Is(err, ErrInvalidPlanOrder) {
		t.Fatalf("err = %v", err)
	}
	if _, err := buildPlan(mk(cs(model.StepCreateFunction, ""), cs(model.StepPublishVersion, ""), cs(model.StepUpdateAlias, ""), cs(model.StepUpdateUnpublishedField, planner.ClassifyFieldAsync))); err != nil {
		t.Fatalf("the right order must plan: %v", err)
	}
}

// --- findings of the second review --------------------------------------------------

// An interrupted onboarding leaves STATE BUSY, generation 0, activeOperationId=op-0
// and no OP#op-0: Run must answer BUSY, not a generation integrity error.
func TestInterruptedOnboardingReadsAsBusyNotAsIntegrity(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	if err := e.store.Do(t.Context(), store.Create(model.State{
		Key: model.Key{PK: rPK, SK: model.SKState}, Availability: model.AvailabilityBusy, Generation: 0,
		ActiveOperationID: store.OnboardOpID, LeaseOwner: "dead/1/exec", LeaseRunID: "99/1", LeaseEpoch: 1, LeaseExpiresAt: e.clk.Now().Add(-1).UnixMilli(),
	})); err != nil {
		t.Fatal(err)
	}
	_, err := Run(t.Context(), e.deps(), e.input(h, "x1"))
	var busy *BusyError
	if !errors.Is(err, ErrBusy) || !errors.As(err, &busy) || busy.OpID != store.OnboardOpID || errors.Is(err, planner.ErrGenerationIntegrity) {
		t.Fatalf("err = %v", err)
	}
}

// Without STATE the onboarding leaves generation 1: a package prepared against
// another generation stops BEFORE the onboarding writes anything.
func TestPackageBaseIsCheckedBeforeTheOnboardingWritesAnything(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	h := e.uploadPkg(i64(5), pkgFn{key: "a", code: "code-a2"})
	rows := e.ddb.Len()
	lamBefore := e.lam.CallCount("PublishVersion") + e.lam.CallCount("CreateAlias") + e.lam.CallCount("UpdateFunctionCode")
	_, err := Run(t.Context(), e.deps(), e.input(h, "x1"))
	if !errors.Is(err, planner.ErrGenerationIntegrity) {
		t.Fatalf("err = %v", err)
	}
	if e.ddb.Len() != rows {
		t.Fatalf("rows written: %d -> %d", rows, e.ddb.Len())
	}
	if got := e.lam.CallCount("PublishVersion") + e.lam.CallCount("CreateAlias") + e.lam.CallCount("UpdateFunctionCode"); got != lamBefore {
		t.Fatal("the onboarding touched Lambda")
	}
	if n := len(e.s3.Versions(rBucket, baseline.Key(rService, rStage, model.OnboardGeneration))); n != 0 {
		t.Fatalf("a baseline was written: %d versions", n)
	}
}

// A lost answer of the reservation is resolved by sending the same write again
// (rule 4): S1 recognises its own replay and the run goes on.
func TestLostAnswerOfTheReservationIsRetried(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.flaky.loseTransactAnswers(1)
	s := mustRun(t, e, e.input(h, "x1"))
	if s.Disposition != DispositionProceed || s.Lease == nil {
		t.Fatalf("session = %+v", s)
	}
}
