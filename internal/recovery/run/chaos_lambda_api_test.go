package run

// Chaos tests of PLAN Annex A section 5, "Lambda API" (CH-05.x), one test per row (T1e, DEV-853).
// They drive the whole deploy (Deploy: Run + Execute + Finish, and Resume) against the fakes of B1.
// The fake Lambda can reject a call (RejectNext) or apply it and lose the answer (LoseResponse);
// where it cannot (an API that stays down, a provisioned concurrency that AWS marks FAILED), a
// wrapper client of this file does it. The helpers here are prefixed clm so that parallel T1
// branches never collide.
//
// Every test that expects the deploy to go through compares it with a control: the same service
// and package deployed with no fault. What the fault cost is only the extra calls and the waits.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// clmService is a service of one function at generation 1 whose live alias serves version 1,
// and the hash of a package with new code for it.
func clmService(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
}

// clmProvisionedService is clmService where the new package asks for provisioned concurrency
// (it lives on the alias, so the function flips directly and the field is set after the move).
func clmProvisionedService(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
}

// clmShape is what a deploy leaves behind: the ledger (kinds and statuses), the traffic (the
// alias), the versions that exist, and STATE as `status` reads it.
type clmShape struct {
	steps    []string
	alias    string
	versions []string
	state    model.State
	result   string
	exit     int
	closed   int64
}

func (e *env) clmShape(t *testing.T, rep Report) clmShape {
	t.Helper()
	var steps []string
	if rep.OperationID != "" {
		for _, r := range e.steps(t, rep.OperationID) {
			steps = append(steps, string(r.Kind)+":"+string(r.Status))
		}
	}
	st := e.state(t)
	// The lease expiry and the baseline reference are not comparable between two environments.
	st.LeaseExpiresAt, st.BaselineRef, st.BaselineSHA256, st.LeaseEpoch = 0, "", "", 0
	return clmShape{steps: steps, alias: e.aliasVersion(t, "a"), versions: e.versionsOf(t, "a"), state: st, result: rep.Result, exit: int(rep.ExitCode), closed: rep.ClosedGeneration}
}

func (s clmShape) require(t *testing.T, what string, want clmShape) {
	t.Helper()
	if !equalStrings(s.steps, want.steps) {
		t.Fatalf("%s: ledger = %v, the control left %v", what, s.steps, want.steps)
	}
	if s.alias != want.alias || !equalStrings(s.versions, want.versions) {
		t.Fatalf("%s: alias %q versions %v, the control left alias %q versions %v", what, s.alias, s.versions, want.alias, want.versions)
	}
	if s.state.Availability != want.state.Availability || s.state.Generation != want.state.Generation || s.state.ActiveOperationID != "" || s.state.LeaseOwner != "" {
		t.Fatalf("%s: STATE = %+v, the control left %+v", what, s.state, want.state)
	}
	if s.result != want.result || s.exit != want.exit || s.closed != want.closed {
		t.Fatalf("%s: report = %s/%d/%d, the control reported %s/%d/%d", what, s.result, s.exit, s.closed, want.result, want.exit, want.closed)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// clmControl deploys the package of setup with no fault on a fresh environment.
func clmControl(t *testing.T, setup func(*testing.T) (*env, string)) (clmShape, *env) {
	t.Helper()
	e, h := setup(t)
	rep, err := Deploy(t.Context(), e.execDeps(), withRequest(e.execInput(h, "control"), "req-1"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("control deploy: %v, %+v", err, rep)
	}
	return e.clmShape(t, rep), e
}

func clmThrottle() error {
	return &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), Type: aws.String("User"), Reason: lambdatypes.ThrottleReasonCallerRateLimitExceeded}
}

func clmBusy() error {
	return &lambdatypes.ResourceConflictException{Message: aws.String("The operation cannot be performed at this time. An update is in progress for resource")}
}

func clmServerError() error {
	return &lambdatypes.ServiceException{Message: aws.String("We encountered an internal error. Please try again.")}
}

// clmLatestSHA is the code hash of $LATEST of function a as the deploy reads it.
func (e *env) clmLatestHash(t *testing.T) string {
	t.Helper()
	out, err := e.execDeps().Clients.Lambda.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(e.names["a"])})
	if err != nil {
		t.Fatal(err)
	}
	return aws.ToString(out.Configuration.CodeSha256)
}

// clmNoTrafficOnNewVersion checks that no invocation of the alias can reach version v.
func (e *env) clmServes(t *testing.T, want string) {
	t.Helper()
	for _, roll := range []float64{0, 0.25, 0.5, 0.75, 0.999} {
		got, err := e.lam.RouteInvocation(e.names["a"], "live", roll)
		if err != nil || got != want {
			t.Fatalf("an invocation of the alias (roll %v) reaches version %q (%v), want %q", roll, got, err, want)
		}
	}
}

// CH-05.1: AWS throttles calls. Each mutating call of the deploy is throttled three times and
// the engine waits (exponential backoff with jitter, on the virtual clock) and calls again. The
// deploy ends exactly as the control: SUCCEEDED, the same ledger, the same versions (a retried
// call published nothing twice), the traffic on the new version and the service free. The
// level is "alone": nobody does anything.
func TestChaos_CH05_1_ThrottlingIsRetriedWithBackoffAndTheDeployEndsAsTheControl(t *testing.T) {
	want, ctrl := clmControl(t, clmService)
	rec, ctx := telemetrytest.NewRecorder(t)
	e, h := clmService(t)
	const throttled = 3
	for _, m := range []string{"UpdateFunctionCode", "PublishVersion", "UpdateAlias"} {
		for range throttled {
			e.lam.RejectNext(m, clmThrottle())
		}
	}

	rep, err := Deploy(ctx, e.execDeps(), withRequest(e.execInput(h, "x1"), "req-1"))

	if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy: %v, %+v", err, rep)
	}
	e.clmShape(t, rep).require(t, "throttled deploy", want)
	for _, m := range []string{"UpdateFunctionCode", "PublishVersion", "UpdateAlias"} {
		if got, ctl := e.lam.CallCount(m), ctrl.lam.CallCount(m); got != ctl+throttled {
			t.Fatalf("%s was called %d times, want the control's %d plus the %d throttled ones", m, got, ctl, throttled)
		}
	}
	// Every throttled call was announced and waited for: a throttled event with the class and a
	// retry event with a positive wait, three of each per method.
	throttledEvents, retryEvents := 0, 0
	for _, sp := range rec.Named(telemetry.SpanStep) {
		for _, ev := range sp.EventsNamed(telemetry.EventThrottled) {
			throttledEvents++
			if got := ev.Attrs["error.class"].AsString(); got != telemetry.ClassThrottle {
				t.Fatalf("throttled event with class %q", got)
			}
		}
		for _, ev := range sp.EventsNamed(telemetry.EventRetry) {
			retryEvents++
			if ev.Attrs["backoff_ms"].AsInt64() <= 0 {
				t.Fatalf("retry event without a wait: %+v", ev.Attrs)
			}
		}
	}
	if throttledEvents != 3*throttled || retryEvents != 3*throttled {
		t.Fatalf("%d throttled and %d retry events, want %d of each", throttledEvents, retryEvents, 3*throttled)
	}
	if v := e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("the alias serves %q, want the new version 2", v)
	}
}

// clmReadHook is the Lambda client of a deploy that tells, before each read of a function, what
// the ledger says about its last step. The Annex says the step goes to UNKNOWN BEFORE the read
// that decides whether the call applied.
type clmReadHook struct {
	shaLambda
	e    *env
	mu   sync.Mutex
	seen []model.StepStatus
}

func (h *clmReadHook) note() {
	st, err := h.e.store.GetState(context.Background(), rPK)
	if err != nil || st.ActiveOperationID == "" {
		return
	}
	rows, err := h.e.store.ListSteps(context.Background(), rPK, st.ActiveOperationID)
	if err != nil || len(rows) == 0 {
		return
	}
	h.mu.Lock()
	h.seen = append(h.seen, rows[len(rows)-1].Status)
	h.mu.Unlock()
}

func (h *clmReadHook) sawUnknownBeforeAread() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.seen {
		if s == model.StepUnknown {
			return true
		}
	}
	return false
}

func (h *clmReadHook) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	h.note()
	return h.shaLambda.GetFunction(ctx, in, o...)
}

func (h *clmReadHook) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	h.note()
	return h.shaLambda.GetAlias(ctx, in, o...)
}

func (h *clmReadHook) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	h.note()
	return h.shaLambda.ListVersionsByFunction(ctx, in, o...)
}

func (e *env) clmHookedDeps() (Deps, *clmReadHook) {
	d := e.execDeps()
	h := &clmReadHook{shaLambda: d.Clients.Lambda.(shaLambda), e: e}
	d.Clients.Lambda = h
	return d, h
}

// CH-05.2: the response is lost (timeout, network) AFTER Lambda applied the change. The step goes
// to UNKNOWN and, before anybody calls again, the function is read to see whether it applied: it
// did, so the step closes CONFIRMED and the same call is NOT repeated. The deploy ends as the
// control (no second version, no second move). Nobody has to do anything.
func TestChaos_CH05_2_LostResponseOfAnAppliedCallIsVerifiedBeforeAnyRetry(t *testing.T) {
	want, ctrl := clmControl(t, clmService)
	for _, tc := range []struct {
		method string
		kind   model.StepKind
	}{
		{"UpdateFunctionCode", model.StepUpdateCode},
		{"PublishVersion", model.StepPublishVersion},
		{"UpdateAlias", model.StepUpdateAlias},
	} {
		t.Run(tc.method, func(t *testing.T) {
			e, h := clmService(t)
			e.lam.LoseResponse(tc.method, 1)
			d, hook := e.clmHookedDeps()
			rep, err := Deploy(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))

			if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) {
				t.Fatalf("deploy: %v, %+v", err, rep)
			}
			e.clmShape(t, rep).require(t, "lost response of "+tc.method, want)
			if got, ctl := e.lam.CallCount(tc.method), ctrl.lam.CallCount(tc.method); got != ctl {
				t.Fatalf("%s was called %d times, the control %d: the applied call was repeated", tc.method, got, ctl)
			}
			if !hook.sawUnknownBeforeAread() {
				t.Fatal("no read of Lambda happened with the step in UNKNOWN: the verification did not follow the loss")
			}
			for _, r := range e.steps(t, rep.OperationID) {
				if r.Kind == tc.kind && r.Status != model.StepConfirmed {
					t.Fatalf("step %s is %s, want CONFIRMED by the verification", r.Kind, r.Status)
				}
			}
		})
	}
}

// CH-05.2, the call did NOT apply (the timeout hit before Lambda did anything): the step is UNKNOWN,
// the function is read and the change is not there. The call is NOT repeated blindly (one call
// only) and the traffic never left version 1.
//
// For a PUBLISH_VERSION (a step before any alias moved that is not the alias itself) the step
// closes FAILED (ErrNotApplied) and the operation BLOCKS CHECK_FAILED: the service stays blocked
// until `resume` retries the step. A move of the alias verified not applied moved no alias, so the
// operation closes FAILED with the service free and the generation unchanged (the outcome follows
// the final state, whichever path found it out). This test pins both and the way out of the first.
func TestChaos_CH05_2_LostResponseOfACallThatDidNotApplyIsVerifiedNotRepeatedBlind(t *testing.T) {
	timeout := func() error {
		return errors.New("net/http: request canceled (Client.Timeout exceeded while awaiting headers)")
	}
	t.Run("PublishVersion blocks CHECK_FAILED and resume finishes", func(t *testing.T) {
		e, h := clmService(t)
		e.lam.RejectNext("PublishVersion", timeout())
		d, hook := e.clmHookedDeps()
		publishBefore := e.lam.CallCount("PublishVersion")

		rep, err := Deploy(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))

		var be *BlockedError
		if !errors.As(err, &be) || be.Reason != model.BlockCheckFailed || rep.Result != string(model.OpBlocked) || rep.ExitCode != ExitBlocked {
			t.Fatalf("err = %v, report %+v, want BLOCKED CHECK_FAILED", err, rep)
		}
		if n := e.lam.CallCount("PublishVersion") - publishBefore; n != 1 {
			t.Fatalf("PublishVersion was called %d times: a lost answer is verified, not repeated blind", n)
		}
		if !hook.sawUnknownBeforeAread() {
			t.Fatal("no read of Lambda happened with the step in UNKNOWN")
		}
		e.clmServes(t, "1")
		if n := e.lam.CallCount("UpdateAlias"); n != 0 {
			t.Fatalf("UpdateAlias was called %d times: the traffic must not move after a failed publish", n)
		}
		if st := e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID == "" {
			t.Fatalf("STATE = %+v, want BLOCKED with the operation open", st)
		}

		// The way out: resume retries the step, now that Lambda answers.
		e.clk.Advance(store.LeaseDuration + time.Minute)
		in, _ := e.resumeInput(t, h)
		rrep, rerr := Resume(t.Context(), d, in)
		if rerr != nil || rrep.ExitCode != ExitOK || rrep.Result != string(model.OpSucceeded) {
			t.Fatalf("resume: %v, %+v", rerr, rrep)
		}
		if v := e.aliasVersion(t, "a"); v != "2" {
			t.Fatalf("the alias serves %q after the resume, want 2", v)
		}
	})

	// A move of the alias that was verified not applied: no alias moved, so there is nothing to
	// restore (no restore row) and the operation closes FAILED, the service free at the SAME
	// generation, and a plain new deploy proceeds.
	t.Run("UpdateAlias closes FAILED with the service free and the generation unchanged", func(t *testing.T) {
		e, h := clmService(t)
		before := e.state(t)
		e.lam.RejectNext("UpdateAlias", timeout())
		d, hook := e.clmHookedDeps()

		rep, err := Deploy(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))

		var of *OperationFailedError
		if !errors.As(err, &of) || of.Reason != model.FailVerifiedNotApplied || rep.Result != string(model.OpFailed) || rep.ExitCode != ExitFailed {
			t.Fatalf("err = %v, report %+v, want FAILED / VERIFIED_NOT_APPLIED with exit code %d", err, rep, ExitFailed)
		}
		// One FAILED move (verified, not repeated) and nothing after it: no restore of an alias that never moved.
		want := []string{"UPDATE_CODE:CONFIRMED", "PUBLISH_VERSION:CONFIRMED", "PREFLIGHT:CONFIRMED", "UPDATE_ALIAS:FAILED"}
		if got := e.clmShape(t, rep).steps; !equalStrings(got, want) {
			t.Fatalf("ledger = %v, want %v", got, want)
		}
		if !hook.sawUnknownBeforeAread() {
			t.Fatal("no read of Lambda happened with the step in UNKNOWN")
		}
		e.clmServes(t, "1")
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" ||
			st.Generation != before.Generation || st.BaselineRef != before.BaselineRef || st.BaselineSHA256 != before.BaselineSHA256 {
			t.Fatalf("STATE = %+v, want the service free, generation and baseline unchanged (before %+v)", st, before)
		}
		rep, err = Deploy(t.Context(), e.execDeps(), withRequest(e.execInput(h, "x2"), "req-2"))
		if err != nil || rep.ExitCode != ExitOK {
			t.Fatalf("the deploy right after: %v, %+v", err, rep)
		}
		if v := e.aliasVersion(t, "a"); v != "2" {
			t.Fatalf("the alias serves %q after the second deploy, want 2", v)
		}
	})
}

// CH-05.2, the verification cannot read either: the step stays UNKNOWN and the service blocks
// AWS_RESULT_UNKNOWN. Nobody guesses: no restore, no second call, the traffic on version 1.
// (The Annex does not say what happens when the verification read also fails; CH-05.4 covers
// the way out, a re-run when the API is back.)
func TestChaos_CH05_2_LostResponseThatCannotBeVerifiedStaysUnknownAndBlocks(t *testing.T) {
	e, h := clmService(t)
	d := e.execDeps()
	gw := &clmGateway{shaLambda: d.Clients.Lambda.(shaLambda), armOn: "PublishVersion", afterArm: clmServerError(), readsOnly: true}
	d.Clients.Lambda = gw
	e.lam.LoseResponse("PublishVersion", 1)
	publishBefore, aliasBefore := e.lam.CallCount("PublishVersion"), e.lam.CallCount("UpdateAlias")

	rep, err := Deploy(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))

	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockAWSResultUnknown || rep.ExitCode != ExitBlocked || rep.Result != string(model.OpBlocked) {
		t.Fatalf("err = %v, report %+v, want BLOCKED AWS_RESULT_UNKNOWN", err, rep)
	}
	var last model.Step
	for _, r := range e.steps(t, rep.OperationID) {
		last = r
	}
	if last.Kind != model.StepPublishVersion || last.Status != model.StepUnknown {
		t.Fatalf("last step = %s %s, want PUBLISH_VERSION UNKNOWN", last.Kind, last.Status)
	}
	if n := e.lam.CallCount("PublishVersion") - publishBefore; n != 1 {
		t.Fatalf("PublishVersion was called %d times, want 1", n)
	}
	if n := e.lam.CallCount("UpdateAlias") - aliasBefore; n != 0 {
		t.Fatalf("UpdateAlias was called %d times: nothing may move on an unknown step", n)
	}
	e.clmServes(t, "1")
	if st := e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID == "" {
		t.Fatalf("STATE = %+v, want BLOCKED with the operation open", st)
	}
}

// clmGateway is the Lambda client of an API that stops answering. From the first call of armOn,
// every call (or, with readsOnly, every READ) fails with afterArm until up() is called. The calls
// that do not reach the fake are counted by method.
type clmGateway struct {
	shaLambda
	armOn     string
	afterArm  error
	readsOnly bool

	mu    sync.Mutex
	down  bool
	armed bool
	hits  map[string]int
}

func (g *clmGateway) up() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down, g.armed = false, true // armed stays true: it does not go down again
}

func (g *clmGateway) refused(method string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hits[method]
}

func (g *clmGateway) gate(method string, read bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.armed && method == g.armOn {
		g.armed, g.down = true, true
	}
	if !g.down || (g.readsOnly && !read) {
		return nil
	}
	if g.hits == nil {
		g.hits = map[string]int{}
	}
	g.hits[method]++
	return g.afterArm
}

func (g *clmGateway) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	if err := g.gate("GetFunction", true); err != nil {
		return nil, err
	}
	return g.shaLambda.GetFunction(ctx, in, o...)
}

func (g *clmGateway) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	if err := g.gate("GetAlias", true); err != nil {
		return nil, err
	}
	return g.shaLambda.GetAlias(ctx, in, o...)
}

func (g *clmGateway) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	if err := g.gate("ListVersionsByFunction", true); err != nil {
		return nil, err
	}
	return g.shaLambda.ListVersionsByFunction(ctx, in, o...)
}

func (g *clmGateway) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	if err := g.gate("GetFunctionConcurrency", true); err != nil {
		return nil, err
	}
	return g.shaLambda.GetFunctionConcurrency(ctx, in, o...)
}

func (g *clmGateway) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	if err := g.gate("GetProvisionedConcurrencyConfig", true); err != nil {
		return nil, err
	}
	return g.shaLambda.GetProvisionedConcurrencyConfig(ctx, in, o...)
}

func (g *clmGateway) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	if err := g.gate("GetFunctionEventInvokeConfig", true); err != nil {
		return nil, err
	}
	return g.shaLambda.GetFunctionEventInvokeConfig(ctx, in, o...)
}

func (g *clmGateway) ListTags(ctx context.Context, in *lambda.ListTagsInput, o ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	if err := g.gate("ListTags", true); err != nil {
		return nil, err
	}
	return g.shaLambda.ListTags(ctx, in, o...)
}

func (g *clmGateway) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, o ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	if err := g.gate("CreateFunction", false); err != nil {
		return nil, err
	}
	return g.shaLambda.CreateFunction(ctx, in, o...)
}

func (g *clmGateway) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	if err := g.gate("DeleteFunction", false); err != nil {
		return nil, err
	}
	return g.shaLambda.DeleteFunction(ctx, in, o...)
}

func (g *clmGateway) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	if err := g.gate("UpdateFunctionCode", false); err != nil {
		return nil, err
	}
	return g.shaLambda.UpdateFunctionCode(ctx, in, o...)
}

func (g *clmGateway) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	if err := g.gate("UpdateFunctionConfiguration", false); err != nil {
		return nil, err
	}
	return g.shaLambda.UpdateFunctionConfiguration(ctx, in, o...)
}

func (g *clmGateway) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	if err := g.gate("PublishVersion", false); err != nil {
		return nil, err
	}
	return g.shaLambda.PublishVersion(ctx, in, o...)
}

func (g *clmGateway) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, o ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	if err := g.gate("CreateAlias", false); err != nil {
		return nil, err
	}
	return g.shaLambda.CreateAlias(ctx, in, o...)
}

func (g *clmGateway) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	if err := g.gate("UpdateAlias", false); err != nil {
		return nil, err
	}
	return g.shaLambda.UpdateAlias(ctx, in, o...)
}

func (g *clmGateway) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	if err := g.gate("PutFunctionConcurrency", false); err != nil {
		return nil, err
	}
	return g.shaLambda.PutFunctionConcurrency(ctx, in, o...)
}

func (g *clmGateway) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	if err := g.gate("DeleteFunctionConcurrency", false); err != nil {
		return nil, err
	}
	return g.shaLambda.DeleteFunctionConcurrency(ctx, in, o...)
}

func (g *clmGateway) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	if err := g.gate("PutProvisionedConcurrencyConfig", false); err != nil {
		return nil, err
	}
	return g.shaLambda.PutProvisionedConcurrencyConfig(ctx, in, o...)
}

func (g *clmGateway) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	if err := g.gate("DeleteProvisionedConcurrencyConfig", false); err != nil {
		return nil, err
	}
	return g.shaLambda.DeleteProvisionedConcurrencyConfig(ctx, in, o...)
}

func (g *clmGateway) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	if err := g.gate("PutFunctionEventInvokeConfig", false); err != nil {
		return nil, err
	}
	return g.shaLambda.PutFunctionEventInvokeConfig(ctx, in, o...)
}

func (g *clmGateway) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	if err := g.gate("DeleteFunctionEventInvokeConfig", false); err != nil {
		return nil, err
	}
	return g.shaLambda.DeleteFunctionEventInvokeConfig(ctx, in, o...)
}

func (g *clmGateway) TagResource(ctx context.Context, in *lambda.TagResourceInput, o ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	if err := g.gate("TagResource", false); err != nil {
		return nil, err
	}
	return g.shaLambda.TagResource(ctx, in, o...)
}

func (g *clmGateway) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, o ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	if err := g.gate("UntagResource", false); err != nil {
		return nil, err
	}
	return g.shaLambda.UntagResource(ctx, in, o...)
}

// CH-05.3, a busy function ("an update is in progress", ResourceConflictException): the engine
// waits and calls again, as for throttling. The deploy ends as the control.
func TestChaos_CH05_3_BusyFunctionWaitsAndRetriesThenTheDeployEndsAsTheControl(t *testing.T) {
	want, ctrl := clmControl(t, clmService)
	rec, ctx := telemetrytest.NewRecorder(t)
	e, h := clmService(t)
	const busy = 3
	for _, m := range []string{"UpdateFunctionCode", "PublishVersion", "UpdateAlias"} {
		for range busy {
			e.lam.RejectNext(m, clmBusy())
		}
	}

	rep, err := Deploy(ctx, e.execDeps(), withRequest(e.execInput(h, "x1"), "req-1"))

	if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy: %v, %+v", err, rep)
	}
	e.clmShape(t, rep).require(t, "busy function", want)
	for _, m := range []string{"UpdateFunctionCode", "PublishVersion", "UpdateAlias"} {
		if got, ctl := e.lam.CallCount(m), ctrl.lam.CallCount(m); got != ctl+busy {
			t.Fatalf("%s was called %d times, want the control's %d plus the %d busy ones", m, got, ctl, busy)
		}
	}
	retries := 0
	for _, sp := range rec.Named(telemetry.SpanStep) {
		for _, ev := range sp.EventsNamed(telemetry.EventRetry) {
			retries++
			if got := ev.Attrs["error.class"].AsString(); got != telemetry.ClassConflict {
				t.Fatalf("retry event with class %q, want conflict", got)
			}
			if ev.Attrs["backoff_ms"].AsInt64() <= 0 {
				t.Fatalf("retry event without a wait: %+v", ev.Attrs)
			}
		}
	}
	if retries != 3*busy {
		t.Fatalf("%d retry events, want %d", retries, 3*busy)
	}
}

// CH-05.3, a call that AWS rejects for good (an invalid parameter, the account concurrency limit):
// it is not retried (waiting does not fix it), the step is FAILED and the traffic is on the
// previous version. The code and the configuration of $LATEST that earlier steps already applied
// are NOT reverted. Before the alias moved the operation closes FAILED and the service is free; once
// the alias moved the traffic goes back by itself and the operation closes ROLLED_BACK.
func TestChaos_CH05_3_RejectedCallFailsTheStepAndTheTrafficIsOnThePreviousVersion(t *testing.T) {
	invalid := func() error {
		return &lambdatypes.InvalidParameterValueException{Message: aws.String("The runtime parameter of nodejs12.x is no longer supported for creating or updating AWS Lambda functions.")}
	}
	accountLimit := func() error {
		return &lambdatypes.InvalidParameterValueException{Message: aws.String("Specified ReservedConcurrentExecutions for function decreases account's UnreservedConcurrentExecution below its minimum value of [100].")}
	}
	newCode := func() string {
		sum := sha256.Sum256([]byte("code-a2"))
		return base64.StdEncoding.EncodeToString(sum[:])
	}()

	t.Run("an invalid parameter before the alias moved ends FAILED and a new deploy proceeds", func(t *testing.T) {
		e, h := clmService(t)
		before := e.state(t)
		e.lam.RejectNext("PublishVersion", invalid())
		publishBefore := e.lam.CallCount("PublishVersion")

		rep, err := Deploy(t.Context(), e.execDeps(), withRequest(e.execInput(h, "x1"), "req-1"))

		var of *OperationFailedError
		if !errors.As(err, &of) || of.Reason != model.FailVerifiedNotApplied || rep.Result != string(model.OpFailed) || rep.ExitCode != ExitFailed {
			t.Fatalf("err = %v, report %+v, want FAILED / VERIFIED_NOT_APPLIED", err, rep)
		}
		if n := e.lam.CallCount("PublishVersion") - publishBefore; n != 1 {
			t.Fatalf("PublishVersion was called %d times: an invalid parameter is not retried", n)
		}
		e.clmServes(t, "1")
		if n := e.lam.CallCount("UpdateAlias"); n != 0 {
			t.Fatalf("UpdateAlias was called %d times: the traffic never needed to move back", n)
		}
		if got := e.clmLatestHash(t); got != newCode {
			t.Fatalf("$LATEST code hash = %s: the code UPDATE_CODE applied was reverted", got)
		}
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Generation != before.Generation ||
			st.BaselineRef != before.BaselineRef {
			t.Fatalf("STATE = %+v, want the service free, generation and baseline unchanged (before %+v)", st, before)
		}
		// "Fix the package and deploy again": the call works now, a plain new deploy proceeds.
		rep, err = Deploy(t.Context(), e.execDeps(), withRequest(e.execInput(h, "x2"), "req-2"))
		if err != nil || rep.ExitCode != ExitOK {
			t.Fatalf("the deploy after the fix: %v, %+v", err, rep)
		}
		if v := e.aliasVersion(t, "a"); v != "2" {
			t.Fatalf("the alias serves %q after the second deploy, want 2", v)
		}
	})

	t.Run("the account concurrency limit after the alias moved rolls the traffic back by itself", func(t *testing.T) {
		e, h := clmProvisionedService(t)
		before := e.state(t)
		e.lam.RejectNext("PutProvisionedConcurrencyConfig", accountLimit())

		rep, err := Deploy(t.Context(), e.execDeps(), withRequest(e.execInput(h, "x1"), "req-1"))

		var rb *RolledBackError
		if !errors.As(err, &rb) || rep.Result != string(model.OpRolledBack) || rep.ExitCode != ExitNotDeployed {
			t.Fatalf("err = %v, report %+v, want ROLLED_BACK with exit code 3", err, rep)
		}
		if n := e.lam.CallCount("PutProvisionedConcurrencyConfig"); n != 1 {
			t.Fatalf("PutProvisionedConcurrencyConfig was called %d times: a limit is not retried", n)
		}
		if n := e.lam.CallCount("UpdateAlias"); n < 2 {
			t.Fatalf("UpdateAlias was called %d times: the alias never moved, so the test proves nothing", n)
		}
		if v := e.aliasVersion(t, "a"); v != "1" {
			t.Fatalf("the alias serves %q, want the previous version 1", v)
		}
		e.clmServes(t, "1")
		if got := e.clmLatestHash(t); got != newCode {
			t.Fatalf("$LATEST code hash = %s: the rollback reverted the code", got)
		}
		after := e.state(t)
		if after.Availability != model.AvailabilityAvailable || after.ActiveOperationID != "" || after.LeaseOwner != "" || after.Generation != before.Generation+1 {
			t.Fatalf("STATE = %+v, want the service free at generation %d", after, before.Generation+1)
		}
	})
}

// CH-05.3, two functions: the account concurrency limit rejects the provisioned concurrency of the
// SECOND function after the first one already moved. Both go back to the previous version (the one
// that failed by itself, the other restored in reverse order of the movement), and no invocation of
// either alias can reach the new versions.
func TestChaos_CH05_3_RejectedCallOfTheSecondFunctionAlsoRestoresTheFirst(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	cfgB := baseConfig()
	cfgB["provisionedConcurrency"] = set(2)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2", config: cfgB})
	before := e.state(t)
	e.lam.RejectNext("PutProvisionedConcurrencyConfig", &lambdatypes.InvalidParameterValueException{Message: aws.String("Specified ReservedConcurrentExecutions for function decreases account's UnreservedConcurrentExecution below its minimum value of [100].")})

	rep, err := Deploy(t.Context(), e.execDeps(), withRequest(e.execInput(h, "x1"), "req-1"))

	var rb *RolledBackError
	if !errors.As(err, &rb) || rep.Result != string(model.OpRolledBack) || rep.ExitCode != ExitNotDeployed {
		t.Fatalf("err = %v, report %+v, want ROLLED_BACK with exit code 3", err, rep)
	}
	// The first function moved (two stages, validated) before the second one failed, and it was
	// restored afterwards: its last UPDATE_ALIAS comes after the failed step, validated.
	var movesOfA, restoresOfA int
	failedAt := -1
	rows := e.steps(t, rep.OperationID)
	for i, r := range rows {
		if r.Status == model.StepFailed {
			failedAt = i
		}
		if r.Kind == model.StepUpdateAlias && r.Function == e.names["a"] && r.Status == model.StepConfirmed {
			if failedAt < 0 {
				movesOfA++
			} else {
				restoresOfA++
			}
		}
	}
	if movesOfA == 0 || restoresOfA != 1 || rows[len(rows)-1].Kind != model.StepValidateService || rows[len(rows)-1].Function != e.names["a"] {
		t.Fatalf("ledger = %v: want the first function moved (%d moves) and restored once (%d) and validated", e.clmShape(t, rep).steps, movesOfA, restoresOfA)
	}
	for _, k := range []string{"a", "b"} {
		if v := aliasVersionOf(t, e, k); v != "1" {
			t.Fatalf("function %s: the alias serves %q, want the previous version 1", k, v)
		}
		for _, roll := range []float64{0, 0.5, 0.999} {
			if got, rerr := e.lam.RouteInvocation(e.names[k], "live", roll); rerr != nil || got != "1" {
				t.Fatalf("function %s: an invocation (roll %v) reaches %q (%v), want 1", k, roll, got, rerr)
			}
		}
	}
	if after := e.state(t); after.Availability != model.AvailabilityAvailable || after.ActiveOperationID != "" || after.Generation != before.Generation+1 {
		t.Fatalf("STATE = %+v, want the service free at generation %d", after, before.Generation+1)
	}
}

func aliasVersionOf(t *testing.T, e *env, key string) string {
	t.Helper()
	out, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names[key]), Name: aws.String("live")})
	if err != nil {
		t.Fatal(err)
	}
	return aws.ToString(out.FunctionVersion)
}

// CH-05.4: the Lambda API does not answer for minutes, from PublishVersion on. The retries run out
// (throttling) or the answer is unknown (5xx), nothing can be verified, and the service is BLOCKED:
// not a guess, not a rollback. The traffic does not change: the running functions do not depend
// on this API (an invocation of the alias still reaches version 1). When the API is back, one
// click (re-run, which resumes) finishes the deploy as the control.
//
// The outage starts at PublishVersion or, for the 5xx, already at UpdateFunctionCode (the first call of
// the deploy). The Lambda busy state (LastUpdateStatus=InProgress) is NOT modeled here: the fake applies
// every update instantly, so LastUpdateStatus is never InProgress, and the engine does not read that
// field; a busy function reaches it as the ResourceConflictException that CH-05.1 retries (clmBusy).
func TestChaos_CH05_4_LambdaApiDownBlocksTheServiceAndAReRunFinishesWhenItIsBack(t *testing.T) {
	want, ctrl := clmControl(t, clmService)
	for _, tc := range []struct {
		name      string
		err       func() error
		throttled bool
		armOn     string // the first Lambda call that finds the API down
		open      model.StepKind
	}{
		{"throttling that does not stop", clmThrottle, true, "PublishVersion", model.StepPublishVersion},
		{"5xx that does not stop", clmServerError, false, "PublishVersion", model.StepPublishVersion},
		{"5xx that does not stop from UpdateFunctionCode", clmServerError, false, "UpdateFunctionCode", model.StepUpdateCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, ctx := telemetrytest.NewRecorder(t)
			e, h := clmService(t)
			d := e.execDeps()
			gw := &clmGateway{shaLambda: d.Clients.Lambda.(shaLambda), armOn: tc.armOn, afterArm: tc.err()}
			d.Clients.Lambda = gw

			rep, err := Deploy(ctx, d, withRequest(e.execInput(h, "x1"), "req-1"))

			var be *BlockedError
			if !errors.As(err, &be) || rep.Result != string(model.OpBlocked) || rep.ExitCode != ExitBlocked {
				t.Fatalf("err = %v, report %+v, want BLOCKED", err, rep)
			}
			if st := e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID == "" {
				t.Fatalf("STATE = %+v, want BLOCKED with the operation open", st)
			}
			if n := gw.refused(tc.armOn); n < 1 {
				t.Fatalf("the API was never down for %s (%d refused calls)", tc.armOn, n)
			}
			if tc.throttled {
				// The policy retried with waits until its attempts ran out (12 attempts for a throttle, 11 waits), and the
				// step is left open (not FAILED): the client may have applied an earlier attempt.
				retries := 0
				for _, sp := range rec.Named(telemetry.SpanStep) {
					for _, ev := range sp.EventsNamed(telemetry.EventRetry) {
						retries++
						if ev.Attrs["backoff_ms"].AsInt64() <= 0 {
							t.Fatalf("retry event without a wait: %+v", ev.Attrs)
						}
					}
				}
				if retries != engine.DefaultThrottleAttempts-1 {
					t.Fatalf("%d retries, want %d (the attempts of the policy for a throttle minus the first)", retries, engine.DefaultThrottleAttempts-1)
				}
				// The wait itself is the backoff_ms of every retry event, asserted above (a clock comparison
				// would only prove that the virtual clock moved).
			}
			if last := e.clmShape(t, rep).steps; len(last) == 0 || last[len(last)-1] == string(tc.open)+":CONFIRMED" || last[len(last)-1] == string(tc.open)+":FAILED" {
				t.Fatalf("ledger = %v: the call that met the outage must be left open (INTENT or UNKNOWN), not guessed", last)
			}
			// Nothing moved and nothing was rolled back: the traffic is where it was.
			if n := e.lam.CallCount("UpdateAlias"); n != 0 {
				t.Fatalf("UpdateAlias was called %d times while the API was down", n)
			}
			e.clmServes(t, "1")

			// The API is back: a re-run (resume) takes the turn, reads what AWS has and finishes.
			gw.up()
			e.clk.Advance(store.LeaseDuration + time.Minute)
			in, _ := e.resumeInput(t, h)
			rrep, rerr := Resume(t.Context(), d, in)
			if rerr != nil || rrep.ExitCode != ExitOK || rrep.Result != string(model.OpSucceeded) {
				t.Fatalf("resume: %v, %+v", rerr, rrep)
			}
			got := e.clmShape(t, rrep)
			got.steps, want.steps = nil, nil // the ledger of the resumed operation has the takeover and the retry
			got.require(t, "deploy resumed after the outage", want)
			if got, ctl := len(e.versionsOf(t, "a")), len(ctrl.versionsOf(t, "a")); got != ctl {
				t.Fatalf("%d versions, the control has %d: the outage duplicated a publish", got, ctl)
			}
		})
	}
}

// clmProvisionedFailed is the Lambda client that makes AWS mark the provisioned concurrency FAILED
// (for example "not enough capacity in the account") right after it accepts the Put.
type clmProvisionedFailed struct {
	shaLambda
	e *env
}

func (c *clmProvisionedFailed) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	out, err := c.shaLambda.PutProvisionedConcurrencyConfig(ctx, in, o...)
	if err == nil {
		err = c.e.lam.SetProvisionedStatus(aws.ToString(in.FunctionName), aws.ToString(in.Qualifier), lambdatypes.ProvisionedConcurrencyStatusEnumFailed, "INSUFFICIENT_CAPACITY")
	}
	return out, err
}

// CH-05.5: the provisioned concurrency does not get ready. While it is IN_PROGRESS the validation
// waits (and the deploy ends as the control); if AWS marks it FAILED, or it is not ready when the
// time is up, the traffic goes back to the previous version by itself: ROLLED_BACK, exit 3, the
// service free at generation + 1, and the code of $LATEST is not reverted.
func TestChaos_CH05_5_ProvisionedConcurrencyThatIsNotReadyWaitsThenRollsBack(t *testing.T) {
	want, _ := clmControl(t, clmProvisionedService)
	newCode := func() string {
		sum := sha256.Sum256([]byte("code-a2"))
		return base64.StdEncoding.EncodeToString(sum[:])
	}()

	t.Run("IN_PROGRESS for a while: the validation waits and the deploy goes through", func(t *testing.T) {
		e, h := clmProvisionedService(t)
		const inProgressReads = 4
		e.lam.SetProvisionedReadyAfter(inProgressReads)

		// The lease is renewed by the waits themselves (clmRenewOnSleep) and the real renewer is stopped,
		// so the virtual clock of the wait cannot race a renewer goroutine (a theoretical flake otherwise).
		// NOT covered here: the real renewer keeping the lease alive during the 15 minute wait of the
		// timeout case below; that interplay stays untested because it needs a real clock.
		d := e.execDeps()
		var holder *atomic.Pointer[Session]
		d.Sleep, holder = e.clmRenewOnSleep()
		s, err := Run(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		t.Cleanup(func() { s.Finish(nil) })
		s.renewer.Stop()
		holder.Store(s)
		res, err := s.Execute()
		if err != nil || res.Status != model.OpSucceeded {
			t.Fatalf("deploy: %v, %+v", err, res)
		}
		rep := Report{Result: string(res.Status), ExitCode: ExitOK, OperationID: res.OpID, ClosedGeneration: res.ClosedGeneration}
		if n := e.lam.CallCount("GetProvisionedConcurrencyConfig"); n < inProgressReads+1 {
			t.Fatalf("the provisioned concurrency was read %d times, want at least %d: nobody waited for it", n, inProgressReads+1)
		}
		e.clmShape(t, rep).require(t, "provisioned concurrency that took a while", want)
	})

	for _, tc := range []struct {
		name  string
		waits bool
		setup func(e *env) (Deps, *atomic.Pointer[Session])
	}{
		{"AWS marks it FAILED", false, func(e *env) (Deps, *atomic.Pointer[Session]) {
			d := e.execDeps()
			d.Clients.Lambda = &clmProvisionedFailed{shaLambda: d.Clients.Lambda.(shaLambda), e: e}
			return d, nil
		}},
		{"it is not ready when the time is up", true, func(e *env) (Deps, *atomic.Pointer[Session]) {
			e.lam.SetProvisionedReadyAfter(1 << 30) // IN_PROGRESS for good
			// The wait is 15 minutes on the virtual clock, three times the lease. With the shared
			// virtual clock the renewer cannot keep up, so this test renews the lease itself on every
			// wait, as the real renewer does every minute (see clmRenewOnSleep).
			d := e.execDeps()
			var holder *atomic.Pointer[Session]
			d.Sleep, holder = e.clmRenewOnSleep()
			return d, holder
		}},
	} {
		t.Run(tc.name+": the traffic goes back by itself", func(t *testing.T) {
			e, h := clmProvisionedService(t)
			before := e.state(t)
			d, holder := tc.setup(e)

			s, err := Run(t.Context(), d, withRequest(e.execInput(h, "x1"), "req-1"))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			t.Cleanup(func() { s.Finish(nil) })
			if holder != nil { // the timeout case: only the test renews, from the sleep
				s.renewer.Stop()
				holder.Store(s)
			}
			start := e.clk.Now()
			res, err := s.Execute()
			rep := reportOfError(err, res, "")
			if err == nil {
				rep = Report{Result: string(res.Status), ExitCode: ExitOK, OperationID: res.OpID}
			}

			var rb *RolledBackError
			if !errors.As(err, &rb) || res.Status != model.OpRolledBack || rep.ExitCode != ExitNotDeployed {
				t.Fatalf("err = %v, result %+v, want ROLLED_BACK with exit code 3", err, res)
			}
			if tc.waits && e.clk.Now().Sub(start) < runtime.DefaultPollTimeout {
				t.Fatalf("the deploy gave up after %v, before the %v of the wait", e.clk.Now().Sub(start), runtime.DefaultPollTimeout)
			}
			if n := e.lam.CallCount("UpdateAlias"); n < 2 {
				t.Fatalf("UpdateAlias was called %d times: the alias never moved, so the test proves nothing", n)
			}
			if v := e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("the alias serves %q, want the previous version 1", v)
			}
			e.clmServes(t, "1")
			if got := e.clmLatestHash(t); got != newCode {
				t.Fatalf("$LATEST code hash = %s: the rollback reverted the code", got)
			}
			after := e.state(t)
			if after.Availability != model.AvailabilityAvailable || after.ActiveOperationID != "" || after.LeaseOwner != "" || after.Generation != before.Generation+1 {
				t.Fatalf("STATE = %+v, want the service free at generation %d", after, before.Generation+1)
			}
			failed := 0
			for _, r := range e.steps(t, rep.OperationID) {
				if r.Status == model.StepFailed {
					failed++
					if r.Kind != model.StepUpdateUnpublishedField {
						t.Fatalf("the failed step is %s, want the provisioned concurrency (UPDATE_UNPUBLISHED_FIELD)", r.Kind)
					}
				}
			}
			if failed != 1 {
				t.Fatalf("failed steps = %d, want exactly the provisioned concurrency", failed)
			}
		})
	}
}

// clmRenewOnSleep is a Sleep for Deps that advances the virtual clock and then renews the lease of
// the session the test registers in the holder it returns, once the real renewer is stopped. It makes a wait
// longer than the lease (the 15 minutes of the provisioned concurrency) possible without a real
// renewer goroutine racing the virtual clock: the renewal is as frequent as the waits, deterministic.
func (e *env) clmRenewOnSleep() (func(context.Context, time.Duration) error, *atomic.Pointer[Session]) {
	holder := &atomic.Pointer[Session]{}
	return func(ctx context.Context, d time.Duration) error {
		if err := e.clk.Sleep(ctx, d); err != nil {
			return err
		}
		if s := holder.Load(); s != nil {
			_ = s.Lease.Renew(ctx)
		}
		return nil
	}, holder
}
