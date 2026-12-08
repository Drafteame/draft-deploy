package run

// Chaos tests of PLAN Annex A section 6, "The new version" (CH-06.x), one test per row.
// They drive the whole deploy (Deploy: Run + Execute + Finish) against the fakes of B1 and
// check the traffic (the alias in the fake Lambda), the status of the operation, the exit
// code, and STATE (availability, generation, baseline) as `status` would read them.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// cbvMetrics plays CloudWatch (alias.Metrics). The fake of B1 has no CloudWatch, so the
// traffic of a scenario is what this double answers, by metric and executed version.
type cbvMetrics struct {
	mu    sync.Mutex
	calls int
	// answer returns the Sum and the number of datapoints of a metric ("Errors" or
	// "Invocations") for an executed version, or an error when CloudWatch is down.
	answer func(metric, version string) (sum float64, datapoints int, err error)
}

func (m *cbvMetrics) GetMetricStatistics(_ context.Context, in *cloudwatch.GetMetricStatisticsInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()
	version := ""
	for _, d := range in.Dimensions {
		if aws.ToString(d.Name) == "ExecutedVersion" {
			version = aws.ToString(d.Value)
		}
	}
	sum, n, err := m.answer(aws.ToString(in.MetricName), version)
	if err != nil {
		return nil, err
	}
	out := &cloudwatch.GetMetricStatisticsOutput{}
	for range n {
		out.Datapoints = append(out.Datapoints, cwtypes.Datapoint{Sum: aws.Float64(sum / float64(n))})
	}
	return out, nil
}

// cbvTraffic is CloudWatch with real traffic on the blue version "1" (1000 invocations)
// and the given number of errors out of 1000 invocations for the new version "2".
func cbvTraffic(greenErrors float64) *cbvMetrics {
	return &cbvMetrics{answer: func(metric, version string) (float64, int, error) {
		switch {
		case metric == "Invocations":
			return 1000, 1, nil
		case version == "2":
			return greenErrors, 1, nil
		}
		return 0, 1, nil
	}}
}

// cbvDeps is execDeps with the given CloudWatch.
func (e *env) cbvDeps(m alias.Metrics) Deps {
	d := e.execDeps()
	d.Clients.Metrics = m
	return d
}

// cbvService is a service of one function at generation 1 whose live alias serves version
// 1, and the hash of a package with new code for it.
func cbvService(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
}

// cbvState is what `status` reads from STATE.
type cbvState struct {
	availability model.Availability
	generation   int64
	baselineRef  string
	baselineSHA  string
	activeOp     string
}

func (e *env) cbvState(t *testing.T) cbvState {
	t.Helper()
	st, err := e.store.GetState(t.Context(), rPK)
	if err != nil {
		t.Fatal(err)
	}
	return cbvState{st.Availability, st.Generation, st.BaselineRef, st.BaselineSHA256, st.ActiveOperationID}
}

// requireFree checks the service is free (AVAILABLE, no active operation) at generation gen.
func requireFree(t *testing.T, s cbvState, gen int64) {
	t.Helper()
	if s.availability != model.AvailabilityAvailable || s.activeOp != "" || s.generation != gen {
		t.Fatalf("STATE = %+v, want AVAILABLE with no active operation at generation %d", s, gen)
	}
}

// requireBaselineServes checks the baseline STATE points to records version v for "a".
func (e *env) requireBaselineServes(t *testing.T, s cbvState, v string) {
	t.Helper()
	st, err := e.store.GetState(t.Context(), rPK)
	if err != nil || st.BaselineRef != s.baselineRef {
		t.Fatalf("state: %v", err)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, refOf(st))
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	if got := servedVersion(doc.Snapshot.Functions["a"]); got != v {
		t.Fatalf("the baseline serves version %q for a, want %q", got, v)
	}
}

// requireNoWrite checks that no call changed AWS since `before` (e.mutations()).
func (e *env) requireNoWrite(t *testing.T, before int, what string) {
	t.Helper()
	if n := e.mutations(); n != before {
		t.Fatalf("%s: AWS was changed (%d mutating calls, want %d)", what, n, before)
	}
}

// CH-06.1, healthcheck: the new version crashes when it is invoked directly, before it
// gets any traffic. The alias never moves, the failure is the healthcheck's (step PREFLIGHT),
// the deploy does not report success, and STATE keeps its generation and baseline.
// How the operation ends (FAILED, free) is the next test.
func TestChaos_CH06_1_NewVersionFailsHealthcheckTrafficNeverMoves(t *testing.T) {
	e, h := cbvService(t)
	before := e.cbvState(t)
	e.failHealth("a", "2")
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"

	rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), in)

	var he *alias.HealthcheckError
	if !errors.As(err, &he) || rep.ExitCode == ExitOK {
		t.Fatalf("err = %v, report = %+v, want a healthcheck failure and a non-zero exit code", err, rep)
	}
	if he.LiveVersion != "1" {
		t.Fatalf("LiveVersion = %q, want the version that keeps serving (1)", he.LiveVersion)
	}
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("the alias serves %q, want the previous version 1", v)
	}
	if n := e.lam.CallCount("UpdateAlias"); n != 0 {
		t.Fatalf("UpdateAlias was called %d times: the new version got traffic", n)
	}
	rows := e.steps(t, rep.OperationID)
	if last := rows[len(rows)-1]; last.Kind != model.StepPreflight || last.Status != model.StepFailed {
		t.Fatalf("last step = %s %s, want a FAILED PREFLIGHT", last.Kind, last.Status)
	}
	after := e.cbvState(t)
	if after.generation != before.generation || after.baselineRef != before.baselineRef || after.baselineSHA != before.baselineSHA {
		t.Fatalf("STATE changed: %+v -> %+v", before, after)
	}
	e.requireBaselineServes(t, after, "1")
}

// CH-06.1, the level "alone": nobody has to do anything but fix and deploy again. A PREFLIGHT
// that fails before any alias moved is a definite rejection with nothing pending: the
// operation closes FAILED (exit 1, VERIFIED_NOT_APPLIED), the service is AVAILABLE with its
// generation and baseline untouched, and a plain re-deploy proceeds.
func TestChaos_CH06_1_FailedHealthcheckLeavesTheServiceFreeToDeployAgain(t *testing.T) {
	e, h := cbvService(t)
	before := e.cbvState(t)
	e.failHealth("a", "2")
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"

	rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), in)

	var he *alias.HealthcheckError
	if !errors.As(err, &he) {
		t.Fatalf("err = %v, want the failed healthcheck as the cause", err)
	}
	e.requireFailedFreeWithoutChange(t, before, rep, err)

	// Fix and deploy again (a new request id: the failed one is answered from its OP).
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	rep, err = Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), withRequest(e.execInput(h, "x2"), "req-2"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the deploy after the fix: %v, report %+v", err, rep)
	}
}

// CH-06.1, errors under traffic: the healthcheck passes but, with real traffic, the error
// rate of the new version passes the threshold after it got a share of the traffic. The
// alias goes back to the previous version by itself: ROLLED_BACK, exit 3, the service is
// free at generation + 1 with a baseline that serves the previous version.
func TestChaos_CH06_1_NewVersionErrorsPastTheThresholdRollBackByThemselves(t *testing.T) {
	e, h := cbvService(t)
	before := e.cbvState(t)
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	// 100 errors out of 1000 invocations is 10%: far over the 0.75% threshold.
	rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(100)), in)

	var rb *RolledBackError
	if !errors.As(err, &rb) || rep.Result != string(model.OpRolledBack) || rep.ExitCode != ExitNotDeployed {
		t.Fatalf("err = %v, report = %+v, want ROLLED_BACK with exit code 3", err, rep)
	}
	if e.lam.CallCount("UpdateAlias") < 2 {
		t.Fatalf("UpdateAlias was called %d times: the new version never got traffic, so the test proves nothing", e.lam.CallCount("UpdateAlias"))
	}
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("the alias serves %q, want the previous version 1", v)
	}
	if out, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names["a"]), Name: aws.String("live")}); err != nil ||
		(out.RoutingConfig != nil && len(out.RoutingConfig.AdditionalVersionWeights) > 0) {
		t.Fatalf("the alias still splits traffic: %+v (%v)", out.RoutingConfig, err)
	}
	after := e.cbvState(t)
	requireFree(t, after, before.generation+1)
	e.requireBaselineServes(t, after, "1")
	if after.baselineRef == before.baselineRef {
		t.Fatal("the rollback closed without writing the new baseline")
	}
	op, err := e.store.GetOp(t.Context(), rPK, rep.OperationID)
	if err != nil || op.Status != model.OpRolledBack || op.Direction != model.DirectionRollback || op.Phase != model.PhaseDone {
		t.Fatalf("op = %+v (%v)", op, err)
	}
	failed := 0
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Status == model.StepFailed {
			failed++
			if r.Kind != model.StepValidateStage {
				t.Fatalf("the failed step is %s, want VALIDATE_STAGE", r.Kind)
			}
		}
	}
	if failed != 1 {
		t.Fatalf("failed steps = %d, want exactly the validation", failed)
	}
}

// CH-06.2: a bug that the validation cannot see. The deploy ends well and nothing flags
// it: SUCCEEDED, exit 0, the new version serves the whole traffic, and the service is
// free at generation + 1. The healthcheck of the new version passes while real requests
// fail, which is the whole point of the row: only a person (monitoring) finds out.
func TestChaos_CH06_2_BugThatPassesValidationDeploysAndNothingDetectsIt(t *testing.T) {
	e, h := cbvService(t)
	// The healthcheck payload is accepted; any other request fails in the new version.
	buggy := func(version string, payload []byte) (fakes.InvokeResult, error) {
		if version == "2" && len(payload) > 0 && string(payload) != "null" && string(payload) != "{}" {
			return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"bug"}`)}, nil
		}
		return fakes.InvokeResult{}, nil
	}
	e.lam.SetInvokeHandler(e.names["a"], "live", buggy)
	e.lam.SetInvokeHandler(e.names["a"], "2", buggy)
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"

	rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), in)

	if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK || len(rep.Warnings) != 0 {
		t.Fatalf("err = %v, report = %+v, want a clean SUCCEEDED with exit code 0", err, rep)
	}
	if v := e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("the alias serves %q, want the new (buggy) version 2", v)
	}
	after := e.cbvState(t)
	requireFree(t, after, 2)
	e.requireBaselineServes(t, after, "2")
	out, err := e.lam.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(e.names["a"]), Qualifier: aws.String("live"), Payload: []byte(`{"order":1}`)})
	if err != nil || aws.ToString(out.FunctionError) == "" {
		t.Fatalf("a real request through the alias = %+v (%v): the scenario has no bug to detect", out, err)
	}
}

// CH-06.2, the way out. The annex says a person recovers with `rollback` from the manual
// workflow, but R4 acts only on an OPEN operation (BLOCKED, or cut mid-way): once the deploy
// closed SUCCEEDED there is no operation to roll back and `rollback` refuses, changing
// nothing. This pins that behavior and flags the gap between the annex and R4: the buggy
// version stays live until a new deploy or `adopt`. When R4 learns to revert a closed deploy
// this test must change with it.
func TestChaos_CH06_2_RollbackOfAClosedBuggyDeployIsRefusedAndChangesNothing(t *testing.T) {
	e, h := cbvService(t)
	rep, err := Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), e.execInput(h, "x1"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("deploy: %v, %+v", err, rep)
	}
	before := e.cbvState(t)
	mut := e.mutations()

	_, err = recover.Rollback(t.Context(), recover.RollbackDeps{
		Store: e.store, Baseline: e.bl, GitHub: fakes.NewGitHub(),
		Clients: recover.RollbackClients{Lambda: e.lam, Invoker: e.lam, Metrics: cbvTraffic(0), Aliases: stubAliases{}, Lifecycle: stubLister{}},
		Sleep:   e.clk.Sleep,
	}, recover.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: "Drafteame/platform-test", Owner: e.owner("rb")})

	if !errors.Is(err, recover.ErrNothingToRollback) {
		t.Fatalf("rollback of a closed deploy: %v, want ErrNothingToRollback", err)
	}
	e.requireNoWrite(t, mut, "rollback of a closed deploy")
	if v := e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("the alias serves %q, want 2: nothing moved", v)
	}
	if after := e.cbvState(t); after != before {
		t.Fatalf("STATE changed: %+v -> %+v", before, after)
	}
}

// CH-06.3: a service with little traffic (fewer than 50 invocations in the window) has no
// data to compare errors, so it is validated with the healthcheck alone, which invokes the
// new version directly BEFORE it gets any traffic. Without a healthcheck it is refused
// before anything is published.
func TestChaos_CH06_3_LowTrafficIsValidatedByTheHealthcheckBeforeAnyTraffic(t *testing.T) {
	e, h := cbvService(t)
	low := &cbvMetrics{answer: func(metric, _ string) (float64, int, error) {
		if metric == "Invocations" {
			return 10, 1, nil // 10 < 50
		}
		return 0, 1, nil
	}}
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"

	rep, err := Deploy(t.Context(), e.cbvDeps(low), in)

	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("deploy: %v, %+v", err, rep)
	}
	row, err := e.store.GetFunction(t.Context(), rPK, rep.OperationID, "a")
	if err != nil || row.TrafficClass != model.TrafficLow {
		t.Fatalf("traffic class = %q (%v), want low", row.TrafficClass, err)
	}
	// The healthcheck invoked the new version directly (qualifier "2") and the ledger has
	// the PREFLIGHT confirmed before the first move of the alias.
	direct := false
	for _, inv := range e.lam.Invocations(e.names["a"]) {
		direct = direct || inv.Qualifier == "2"
	}
	if !direct {
		t.Fatal("nobody invoked version 2 directly")
	}
	kinds := stepKinds(e.steps(t, rep.OperationID))
	pre, mv := -1, -1
	for i, k := range kinds {
		if k == model.StepPreflight && pre < 0 {
			pre = i
		}
		if k == model.StepUpdateAlias && mv < 0 {
			mv = i
		}
	}
	if pre < 0 || mv < 0 || pre > mv {
		t.Fatalf("steps = %v: the healthcheck (PREFLIGHT) must come before the alias moves", kinds)
	}
	if v := e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("the alias serves %q, want 2", v)
	}
}

func TestChaos_CH06_3_LowTrafficWithoutAHealthcheckIsRejectedBeforePublishing(t *testing.T) {
	e, h := cbvService(t)
	before := e.cbvState(t)
	mut := e.mutations()
	low := &cbvMetrics{answer: func(string, string) (float64, int, error) { return 0, 0, nil }} // no datapoints: low traffic
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	in.Health = alias.Health{} // no healthcheck configured

	rep, err := Deploy(t.Context(), e.cbvDeps(low), in)

	if !errors.Is(err, alias.ErrHealthcheckRequired) || rep.ExitCode == ExitOK {
		t.Fatalf("err = %v, report = %+v, want ErrHealthcheckRequired and a non-zero exit code", err, rep)
	}
	e.requireNoWrite(t, mut, "a service with low traffic and no healthcheck")
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("the alias serves %q, want 1", v)
	}
	if versions := e.versionsOf(t, "a"); len(versions) != 1 {
		t.Fatalf("versions = %v: a new version was published", versions)
	}
	e.requireFailedFreeWithoutChange(t, before, rep, err)
}

// requireFailedFreeWithoutChange checks a definite rejection before any alias moved: the
// operation ended FAILED (VERIFIED_NOT_APPLIED, exit 1, OperationFailedError), the service
// is AVAILABLE with no active operation and no lease, and generation and baseline are the
// ones before.
func (e *env) requireFailedFreeWithoutChange(t *testing.T, before cbvState, rep Report, err error) {
	t.Helper()
	var failed *OperationFailedError
	if !errors.As(err, &failed) || failed.Reason != model.FailVerifiedNotApplied {
		t.Fatalf("err = %v, want OperationFailedError (VERIFIED_NOT_APPLIED)", err)
	}
	if rep.Result != string(model.OpFailed) || rep.FailReason != string(model.FailVerifiedNotApplied) || rep.ExitCode != ExitFailed || rep.Reason != "" || rep.OperationID == "" {
		t.Fatalf("report = %+v, want FAILED / VERIFIED_NOT_APPLIED with exit code %d", rep, ExitFailed)
	}
	after := e.cbvState(t)
	requireFree(t, after, before.generation)
	if after.baselineRef != before.baselineRef || after.baselineSHA != before.baselineSHA {
		t.Fatalf("STATE changed: %+v -> %+v", before, after)
	}
	if st := e.state(t); st.LeaseOwner != "" {
		t.Fatalf("the lease is still held: %+v", st)
	}
	op, gerr := e.store.GetOp(t.Context(), rPK, rep.OperationID)
	if gerr != nil || op.Status != model.OpFailed || op.FailReason != model.FailVerifiedNotApplied {
		t.Fatalf("op = %+v (%v)", op, gerr)
	}
}

// CH-06.4: CloudWatch does not answer when the traffic is measured. The deploy cannot tell
// low from real traffic, so it stops before it publishes the new version: no AWS change at
// all, the alias on the previous version, generation and baseline untouched.
func TestChaos_CH06_4_CloudWatchDownWhenMeasuringTrafficStopsBeforePublishing(t *testing.T) {
	e, h := cbvService(t)
	before := e.cbvState(t)
	mut := e.mutations()
	cw := &cbvMetrics{answer: func(string, string) (float64, int, error) {
		return 0, 0, errors.New("cloudwatch: connection reset by peer")
	}}
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"

	rep, err := Deploy(t.Context(), e.cbvDeps(cw), in)

	if !errors.Is(err, alias.ErrBaselineUnavailable) || rep.ExitCode == ExitOK {
		t.Fatalf("err = %v, report = %+v, want ErrBaselineUnavailable and a non-zero exit code", err, rep)
	}
	e.requireNoWrite(t, mut, "CloudWatch down at the baseline")
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("the alias serves %q, want 1", v)
	}
	if versions := e.versionsOf(t, "a"); len(versions) != 1 {
		t.Fatalf("versions = %v: a new version was published", versions)
	}
	if len(e.steps(t, rep.OperationID)) != 0 {
		t.Fatalf("steps = %v: nothing should have run", stepKinds(e.steps(t, rep.OperationID)))
	}
	e.requireFailedFreeWithoutChange(t, before, rep, err)
}

// CH-06.4, the level "one click": re-run when CloudWatch is back. The failure at the
// baseline closed FAILED (the service is free), so a plain re-run deploys.
func TestChaos_CH06_4_AfterCloudWatchIsBackAReRunDeploys(t *testing.T) {
	e, h := cbvService(t)
	down := true
	cw := &cbvMetrics{answer: func(metric, version string) (float64, int, error) {
		if down {
			return 0, 0, errors.New("cloudwatch: connection reset by peer")
		}
		return cbvTraffic(0).answer(metric, version)
	}}
	before := e.cbvState(t)
	rep1, err := Deploy(t.Context(), e.cbvDeps(cw), withRequest(e.execInput(h, "x1"), "req-1"))
	if !errors.Is(err, alias.ErrBaselineUnavailable) {
		t.Fatalf("first run: %v", err)
	}
	e.requireFailedFreeWithoutChange(t, before, rep1, err)
	down = false
	rep, err := Deploy(t.Context(), e.cbvDeps(cw), withRequest(e.execInput(h, "x2"), "req-2"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the re-run once CloudWatch is back: %v, %+v", err, rep)
	}
	if v := e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("the alias serves %q, want 2", v)
	}
}

// CH-06.5: CloudWatch stops answering in the middle of a deploy that has real traffic.
// Real traffic is not approved blind: the failure to read the metrics fails the validation
// and the alias goes back to the previous version (ROLLED_BACK, exit 3), the service free at
// generation + 1. When CloudWatch is back, a new run deploys.
func TestChaos_CH06_5_CloudWatchDownMidDeployWithTrafficRollsBack(t *testing.T) {
	e, h := cbvService(t)
	before := e.cbvState(t)
	down := true
	cw := &cbvMetrics{answer: func(metric, version string) (float64, int, error) {
		// The baseline (the previous version) is read; the new version's metrics are not.
		if down && version == "2" {
			return 0, 0, errors.New("cloudwatch: i/o timeout")
		}
		return cbvTraffic(0).answer(metric, version)
	}}
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"

	rep, err := Deploy(t.Context(), e.cbvDeps(cw), in)

	var rb *RolledBackError
	if !errors.As(err, &rb) || rep.Result != string(model.OpRolledBack) || rep.ExitCode != ExitNotDeployed {
		t.Fatalf("err = %v, report = %+v, want ROLLED_BACK with exit code 3", err, rep)
	}
	if e.lam.CallCount("UpdateAlias") < 2 {
		t.Fatalf("UpdateAlias was called %d times: the new version never got traffic, so the test proves nothing", e.lam.CallCount("UpdateAlias"))
	}
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("the alias serves %q, want the previous version 1", v)
	}
	after := e.cbvState(t)
	requireFree(t, after, before.generation+1)
	e.requireBaselineServes(t, after, "1")

	// The rolled back deploy closed generation 2: the new package is prepared on it.
	down = false
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	rep, err = Deploy(t.Context(), e.cbvDeps(cw), withRequest(e.execInput(h2, "x2"), "req-2"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the re-run once CloudWatch is back: %v, %+v", err, rep)
	}
}

func withRequest(in Input, id string) Input {
	in.RequestID = id
	return in
}
