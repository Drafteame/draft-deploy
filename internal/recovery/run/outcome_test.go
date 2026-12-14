package run

import (
	"errors"
	"fmt"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

func TestClassifyOutcomeRealCases(t *testing.T) {
	val := func(kind alias.ValidationKind, reason string) error {
		return &RolledBackError{OpID: "op-7d1a62adf55a90c6", Cause: fmt.Errorf("alias: %w", &alias.ValidationError{
			Function: "platform-test-dev-tracehttp", Version: "390", Reason: reason, Kind: kind})}
	}
	for _, tc := range []struct {
		name      string
		err       error
		rep       Report
		stage     string
		want      outcome.ID
		wantTitle string
	}{
		{"rollback of op-7d1a62adf55a90c6", val(alias.ValidationNoData, "no invocation datapoints for green"), Report{ExitCode: ExitNotDeployed}, "dev",
			outcome.RolledBackNoData, "tracehttp was rolled back: the new version could not be validated"},
		{"error rate", val(alias.ValidationErrors, "green error rate 0.0320 exceeded policy"), Report{}, "dev", outcome.RolledBackErrors, "tracehttp was rolled back: the new version had too many errors"},
		{"healthcheck", &RolledBackError{OpID: "op-1", Cause: &alias.HealthcheckError{Function: "platform-test-dev-tracehttp", Reason: "HTTP status 500", Status: 500}}, Report{}, "dev",
			outcome.RolledBackHealthcheck, "tracehttp was rolled back: the new version failed its healthcheck"},
		{"preflight healthcheck 500", &alias.HealthcheckError{Function: "platform-test-dev-tracehttp", Qualifier: "400", Reason: "HTTP status 500", Status: 500, StatusRule: true, LiveVersion: "399"}, Report{Result: "FAILED"}, "dev",
			outcome.PreflightFailed, "tracehttp v400 failed its healthcheck before receiving traffic (HTTP 500)"},
		{"stale package", &planner.StalePackageError{Base: 61, Current: 62}, Report{}, "dev", outcome.StalePackage, "platform-test was not deployed: another deploy closed first"},
		{"busy", &BusyError{OpID: "op-9", RunID: "123", LeaseExpiresAt: time.Now().Add(time.Minute).UnixMilli()}, Report{}, "dev", outcome.Busy, "platform-test was not deployed: another deploy is running"},
		{"drift", &BlockedError{OpID: "op-2", Reason: model.BlockDrift, Cause: &planner.DriftError{}}, Report{}, "dev", outcome.BlockedDrift, "platform-test is blocked: AWS changed outside draft-deploy"},
		{"resume required", fmt.Errorf("%w (operation op-3 is RUNNING)", ErrResumeRequired), Report{}, "dev", outcome.Interrupted, "platform-test: the deploy was interrupted"},
		{"invalid config", fmt.Errorf("%w: bad", ErrInvalidInput), Report{}, "dev", outcome.ConfigError, "platform-test was not deployed: the configuration is invalid"},
		{"preflight", &OperationFailedError{OpID: "op-4", Reason: model.FailPreflightRefused}, Report{}, "dev", outcome.PreflightFailed, "platform-test was not deployed: the new version failed the preflight check"},
		{"split alias left by an earlier deploy", fmt.Errorf("%w\nan earlier deploy left it", deployer.RoleCompatibilityError{FunctionName: "platform-test-dev-tracehttp", Alias: "live", SplitAlias: true}), Report{}, "dev",
			outcome.Interrupted, "tracehttp: the deploy was interrupted"},
		{"noop", nil, Report{Result: "SUCCEEDED", NoChange: true}, "dev", outcome.NoOp, "platform-test: nothing to deploy"},
		{"succeeded", nil, Report{Result: "SUCCEEDED"}, "dev", outcome.Succeeded, "platform-test was deployed"},
		{"unknown", errors.New("boom"), Report{}, "dev", outcome.Failed, "platform-test was not deployed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := BuildOutcome(tc.err, tc.rep, "platform-test", tc.stage, outcome.Env{})
			if o.ID != tc.want || o.Title != tc.wantTitle {
				t.Fatalf("outcome = %s %q, want %s %q (why %q)", o.ID, o.Title, tc.want, tc.wantTitle, o.Why)
			}
		})
	}
}

// A refused rollout configuration lists every problem in the why of the outcome, one per line, not only the first.
func TestConfigErrorOutcomeListsEveryRolloutProblem(t *testing.T) {
	sec := func(v int) *int { return &v }
	_, err := strategy.Resolve("dev", &config.RolloutSettings{Strategy: "gradual", Steps: []int{10}, StepSeconds: sec(120), BakeSeconds: sec(30), PingSpacingSeconds: sec(2)}, strategy.Flags{})
	o := BuildOutcome(err, Report{ExitCode: ExitFailed}, "platform-test", "dev", outcome.Env{})
	if o.ID != outcome.ConfigError || strings.Count(o.Why, "\n  - stage dev: ") != 3 {
		t.Fatalf("outcome %s, why:\n%s", o.ID, o.Why)
	}
}

// A rollback leaves deploy.error.* on the root span, in the words of the catalog (CloudWatch down with traffic: the new
// version is not approved blind).
func TestRolledBackDeployTagsTheRootSpanWithTheCatalogMessage(t *testing.T) {
	e, h := cbvService(t)
	cw := &cbvMetrics{answer: func(metric, version string) (float64, int, error) {
		if version == "2" {
			return 0, 0, errors.New("cloudwatch: i/o timeout")
		}
		return cbvTraffic(0).answer(metric, version)
	}}
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	rec, ctx := telemetrytest.NewRecorder(t)
	rep, err := Deploy(ctx, e.cbvDeps(cw), in)
	var rb *RolledBackError
	if !errors.As(err, &rb) {
		t.Fatalf("err = %v %+v, want a rollback", err, rep)
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.error.id", "rolled_back.no_data")
	if got := run.String("deploy.error.action"); got == "" || run.String("deploy.error.title") == "" {
		t.Fatalf("deploy.error.title/action missing on the root span")
	}
}

// DEV-1019: a rollback for no data in a strict stage cites the classification made before the deploy and the grace, never "blue had 0".
func TestNoDataWhyCitesTheBaselineAndTheGrace(t *testing.T) {
	reason := "no invocation datapoints for green over the rollout: blue had 3600 invocations in the 5 min before the deploy; the new version had none after a 180 s grace"
	err := &RolledBackError{OpID: "op-bf8fa1406cd36349", Cause: fmt.Errorf("alias: %w", &alias.ValidationError{
		Function: "platform-test-dev-tracehttp", Version: "397", Reason: reason, Kind: alias.ValidationNoData})}
	o := BuildOutcome(err, Report{ExitCode: ExitNotDeployed}, "platform-test", "prod", outcome.Env{})
	want := "CloudWatch had no invocation data for the new version: blue had 3600 invocations in the 5 min before the deploy; the new version had none after a 180 s grace"
	if o.ID != outcome.RolledBackNoData || o.Why != want {
		t.Fatalf("outcome = %s, why %q, want %s with %q", o.ID, o.Why, outcome.RolledBackNoData, want)
	}
	if !strings.Contains(o.Action, "logs and metrics of the green version") {
		t.Fatalf("action = %q, want the strict action (not push again)", o.Action)
	}
}

// R5 of the catalog batch: a healthcheck that fails before the new version gets traffic says that nothing changed and what is live.
func TestPreflightOutcomeSaysNothingChanged(t *testing.T) {
	err := &alias.HealthcheckError{Function: "platform-test-dev-tracehttp", Qualifier: "400", Reason: "HTTP status 500", Status: 500, StatusRule: true, LiveVersion: "399"}
	o := BuildOutcome(err, Report{Result: "FAILED"}, "platform-test", "dev", outcome.Env{})
	if o.Why != "Nothing changed for users; the live version is still v399." || o.Action != "Fix the healthcheck or the code and push again." {
		t.Fatalf("why %q action %q", o.Why, o.Action)
	}
}

// Two functions of the same service fail their healthcheck before they get traffic: the outcome names both. The semantics are the
// cause's (FAILED, nothing moved); the other function only reaches the title, the why and the table.
func TestFailedPreflightOfTwoFunctionsNamesBoth(t *testing.T) {
	e, in, _, d := parService(t, 2, 2)
	// Both preflights are in flight before either answers: the first failure stops new work, not the lanes that already run.
	var both sync.WaitGroup
	both.Add(2)
	for _, k := range []string{"f00", "f01"} {
		var once sync.Once
		e.lam.SetInvokeHandler(e.names[k], "2", func(string, []byte) (fakes.InvokeResult, error) {
			once.Do(both.Done)
			both.Wait()
			return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"boom"}`)}, nil
		})
	}
	rep, err := Deploy(t.Context(), d, in)
	var he *alias.HealthcheckError
	if !errors.As(err, &he) || rep.ExitCode == ExitOK {
		t.Fatalf("err = %v, report = %+v, want a healthcheck failure", err, rep)
	}
	o := BuildOutcome(err, rep, "svc", "dev", outcome.Env{})
	if o.ID != outcome.PreflightFailed {
		t.Fatalf("outcome %s, want preflight_failed", o.ID)
	}
	if !strings.Contains(o.Title, " and 1 more function failed the healthcheck before receiving traffic (function error Unhandled)") {
		t.Fatalf("title = %q, want it to name one more function", o.Title)
	}
	if !strings.Contains(o.Why, "f00") || !strings.Contains(o.Why, "f01") {
		t.Fatalf("why = %q, want both functions", o.Why)
	}
	if len(o.Functions) != 2 {
		t.Fatalf("functions table = %+v, want both functions", o.Functions)
	}
}

func TestMoreThanFiveFailedFunctionsAreSummarised(t *testing.T) {
	f := outcome.Facts{Service: "svc", Stage: "dev", Function: "f0", Reason: "HTTP 500", Version: "3"}
	for i := 1; i <= 6; i++ {
		f.Also = append(f.Also, outcome.FailedFunction{Function: fmt.Sprintf("f%d", i), Reason: "HTTP 500"})
	}
	title, why, _ := outcome.Of(outcome.RolledBackHealthcheck, f)
	if title != "f0 and 6 more functions were rolled back: the new versions failed their healthcheck" {
		t.Fatalf("title = %q", title)
	}
	if want := "Failed: f0 (HTTP 500); f1 (HTTP 500); f2 (HTTP 500); f3 (HTTP 500); f4 (HTTP 500); and 2 more."; why != want {
		t.Fatalf("why = %q, want %q", why, want)
	}
}
