package run

// The structural test of the throttling work: a Lambda that answers 429 TooManyRequestsException to the
// first N calls of EVERY operation (N = 3, inside every retry budget, and 11, the last attempt of the 12 of
// the retrying client and of the engine) must never make a deploy fail, roll back or block, and must leave
// AWS in the state the fault-free run leaves. The clients are the production decorator, ratelimit.Wrap, in
// front of the fake: the same code path as productionClients.

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// throttledOps are the operations the deploy sends to the fake Lambda.
var throttledOps = []string{
	"GetFunction", "GetAlias", "ListVersionsByFunction", "GetFunctionConcurrency", "GetProvisionedConcurrencyConfig",
	"GetFunctionEventInvokeConfig", "ListTags", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion",
	"UpdateAlias", "CreateAlias", "DeleteFunction", "PutFunctionConcurrency", "DeleteFunctionConcurrency", "TagResource",
	"UntagResource", "Invoke",
}

func tooManyRequests() error {
	return &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), Type: aws.String("User"), Reason: lambdatypes.ThrottleReasonCallerRateLimitExceeded}
}

// throttleFirst makes the first n calls of EVERY operation answer 429, without applying anything.
func throttleFirst(l *fakes.Lambda, n int) {
	for _, op := range throttledOps {
		for range n {
			l.RejectNext(op, tooManyRequests())
		}
	}
}

// fullLambda completes d's Lambda to a ratelimit.Full with the stubs of the test environment.
type fullLambda struct {
	awsapi.Lambda
	awsapi.LambdaAliasLister
	awsapi.LambdaPermissions
	awsapi.LambdaInvoker
	ratelimit.TriggerAPI
}

// retryingClients puts the production decorator in front of d's Lambda and hands it to every client the
// steps and the observation read through, as productionClients does. Its clock is its own, so the waits of
// the retries do not age the lease of the test.
func (e *env) retryingClients(t *testing.T, d Deps) (Deps, *ratelimit.Client) {
	d, w, _, _ := e.retryingClientsWith(t, d)
	return d, w
}

// retryingClientsWith is retryingClients that also returns the Limiter and the clock the decorator sleeps on.
func (e *env) retryingClientsWith(t *testing.T, d Deps) (Deps, *ratelimit.Client, *ratelimit.Limiter, *vclock) {
	t.Helper()
	clk := newVClock()
	cfg := ratelimit.DefaultConfig()
	cfg.Clock = clk
	lim, err := ratelimit.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	w := ratelimit.Wrap(lim, fullLambda{d.Clients.Lambda, stubAliases{}, stubPerm{}, e.lam, stubTrig{}},
		ratelimit.WithReadPolicy(ratelimit.ReadPolicy{Clock: clk}))
	d.Clients.Lambda, d.Clients.Reader, d.Clients.Invoker = w, w, w
	d.Clients.Aliases, d.Clients.Lifecycle, d.Clients.Triggers, d.Clients.Permissions = w, w, w, w
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		return e.observeOn(ctx, w, aliasName, targets)
	}
	return d, w, lim, clk
}

// lamState is what AWS holds for the first n functions: the alias, its versions and the code of $LATEST.
func (e *env) lamState(t *testing.T, n int) string {
	t.Helper()
	var b strings.Builder
	for i := range n {
		name := e.names[fmt.Sprintf("f%02d", i)]
		al, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(name), Name: aws.String("live")})
		if err != nil {
			t.Fatal(err)
		}
		vs, err := e.lam.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(name)})
		if err != nil {
			t.Fatal(err)
		}
		var versions []string
		for _, v := range vs.Versions {
			versions = append(versions, aws.ToString(v.Version)+":"+aws.ToString(v.CodeSha256))
		}
		w := ""
		if al.RoutingConfig != nil {
			w = fmt.Sprint(al.RoutingConfig.AdditionalVersionWeights)
		}
		fmt.Fprintf(&b, "%s alias=%s weights=%s versions=%v\n", name, aws.ToString(al.FunctionVersion), w, versions)
	}
	return b.String()
}

// serviceFor builds the scenario: n functions with new code, the strategy and the pool size.
func serviceFor(t *testing.T, staged bool, n, pool int) (*env, Input, Deps) {
	t.Helper()
	if staged {
		cw := &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
		e, in, _, d := stratService(t, n, pool, "gradual", cw)
		return e, in, d
	}
	e, in, _, d := parService(t, n, pool)
	return e, in, d
}

// A fault-free run and a run in which the first N calls of every Lambda operation are throttled end the
// same way (SUCCEEDED, every step CONFIRMED) and leave AWS in the same state, for the direct and the one-step gradual
// strategy, one lane at a time and in the pool.
func TestEveryLambdaOperationThrottledNTimesStillDeploysCleanly(t *testing.T) {
	const functions = 3
	for _, staged := range []bool{false, true} {
		for _, pool := range []int{1, 3} {
			name := fmt.Sprintf("staged=%t/pool=%d", staged, pool)
			t.Run(name, func(t *testing.T) {
				ref, rin, rd := serviceFor(t, staged, functions, pool)
				rrep, err := Deploy(t.Context(), rd, rin)
				if err != nil || rrep.Result != string(model.OpSucceeded) {
					t.Fatalf("fault-free run: %v %+v", err, rrep)
				}
				want := ref.lamState(t, functions)

				for _, n := range []int{3, 11} {
					t.Run(fmt.Sprintf("first %d calls of each operation", n), func(t *testing.T) {
						e, in, d := serviceFor(t, staged, functions, pool)
						d, _ = e.retryingClients(t, d)
						throttleFirst(e.lam, n)
						rep, err := Deploy(t.Context(), d, in)
						if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK {
							t.Fatalf("throttled run: %v %+v (a 429 must never fail, roll back or block a deploy)", err, rep)
						}
						requireAllConfirmed(t, e.steps(t, rep.OperationID))
						if got := e.lamState(t, functions); got != want {
							t.Fatalf("AWS state differs from the fault-free run:\n%s\nwant:\n%s", got, want)
						}
						if e.lam.CallCount("GetAlias") <= n || e.lam.CallCount("UpdateAlias") <= n {
							t.Fatalf("the faults were not exercised: GetAlias %d, UpdateAlias %d calls", e.lam.CallCount("GetAlias"), e.lam.CallCount("UpdateAlias"))
						}
					})
				}
			})
		}
	}
}

// aliasGate answers a throttle that already outlived the retries (what the retrying client returns after
// its attempts) to the FIRST GetAlias of each function the predicate names, once armed: the read the alias
// move starts from. The reads of the restore that follow pass.
type aliasGate struct {
	*ratelimit.Client
	armed  atomic.Bool
	deny   func(function string) bool
	mu     sync.Mutex
	denied map[string]bool
}

func (g *aliasGate) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	fn := aws.ToString(in.FunctionName)
	if g.armed.Load() && g.deny(fn) {
		g.mu.Lock()
		first := !g.denied[fn]
		g.denied[fn] = true
		g.mu.Unlock()
		if first {
			return nil, tooManyRequests()
		}
	}
	return g.Client.GetAlias(ctx, in, o...)
}

// gated wires the gate in front of every client that reads aliases. The gate arms at the publication
// numbered armAfter: the next alias read is the one the move starts from, before its step exists.
func (e *env) gated(t *testing.T, armAfter int, d Deps, pl *pLambda, deny func(string) bool) (Deps, *aliasGate) {
	t.Helper()
	d, w := e.retryingClients(t, d)
	g := &aliasGate{Client: w, deny: deny, denied: map[string]bool{}}
	d.Clients.Lambda, d.Clients.Reader, d.Clients.Aliases = g, g, g
	var published atomic.Int64
	pl.hook = func(method, _ string) error {
		if method == "PublishVersion" && published.Add(1) == int64(armAfter) {
			g.armed.Store(true)
		}
		return nil
	}
	return d, g
}

func requireFailedFree(t *testing.T, e *env, rep Report, err error, n int) {
	t.Helper()
	if rep.Result != string(model.OpFailed) || rep.FailReason != string(model.FailVerifiedNotApplied) || rep.ExitCode != ExitFailed {
		t.Fatalf("report = %+v (%v), want FAILED / VERIFIED_NOT_APPLIED", rep, err)
	}
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Kind == model.StepUpdateAlias {
			t.Fatalf("an UPDATE_ALIAS row exists: %+v", r)
		}
	}
	e.requireAliasesOn(t, n, "1")
	if st := e.cbvState(t); st.availability != model.AvailabilityAvailable || st.activeOp != "" {
		t.Fatalf("the service is not free: %+v", st)
	}
}

func (e *env) requireRolledBack(t *testing.T, res *Result, n int) {
	t.Helper()
	if res.Status != model.OpRolledBack {
		t.Fatalf("result = %+v, want ROLLED_BACK (an exhausted throttle is a definite rejection: what moved is restored)", res)
	}
	e.requireAliasesOn(t, n, "1")
}

// A 429 on the read the first alias move starts from, longer than the retry budget, with NO alias moved:
// the traffic never changed, so the operation closes FAILED (VERIFIED_NOT_APPLIED), the service is free.
// (rdtest-par-11 BLOCKED with AWS_ERROR here.)
func TestThrottledPreRunReadWithNoAliasMovedClosesFailed(t *testing.T) {
	e, in, pl, d := parService(t, 3, 1)
	d, _ = e.gated(t, 1, d, pl, func(string) bool { return true })
	rep, err := Deploy(t.Context(), d, in)
	requireFailedFree(t, e, rep, err, 3)
}

// The same read for the lane of f01 after f00 already moved (the ROLLED_BACK cases of the scenario): an
// exhausted throttle is a definite rejection, so what moved is restored atomically.
func TestThrottledPreRunReadAfterAnotherLaneMovedRollsBack(t *testing.T) {
	e, in, pl, d := parService(t, 3, 1)
	slow := e.names["f01"]
	d, _ = e.gated(t, 2, d, pl, func(fn string) bool { return fn == slow })
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, _ := s.Execute()
	e.requireRolledBack(t, res, 3)
	row, gerr := e.store.GetFunction(t.Context(), rPK, res.OpID, "f01")
	if gerr != nil || !strings.Contains(row.FailureCause, "throttle") {
		t.Fatalf("FUNCTION row of f01 = %+v (%v), want the throttle recorded as its failure cause", row, gerr)
	}
}

// In the pool the same failure ends FAILED or ROLLED_BACK, never BLOCKED.
func TestThrottledPreRunReadInThePoolNeverBlocks(t *testing.T) {
	e, in, pl, d := parService(t, 6, 3)
	slow := e.names["f03"]
	d, _ = e.gated(t, 6, d, pl, func(fn string) bool { return fn == slow })
	rep, _ := Deploy(t.Context(), d, in)
	if rep.Result != string(model.OpFailed) && rep.Result != string(model.OpRolledBack) {
		t.Fatalf("report = %+v: want FAILED or ROLLED_BACK, never BLOCKED or SUCCEEDED", rep)
	}
}

// An engine step that exhausts its retries on a throttle, with NOTHING moved: FAILED.
func TestEngineStepThrottledBeyondItsRetriesWithNothingMovedClosesFailed(t *testing.T) {
	e, in, pl, d := parService(t, 3, 1)
	d, _ = e.retryingClients(t, d)
	pl.hook = func(method, fn string) error {
		if method == "PublishVersion" && fn == e.names["f00"] {
			return tooManyRequests()
		}
		return nil
	}
	rep, err := Deploy(t.Context(), d, in)
	requireFailedFree(t, e, rep, err, 3)
}

// An engine step that exhausts its retries on a throttle after another lane moved: atomic rollback, for a
// step before the alias (PublishVersion of f01) and for the alias move itself (UpdateAlias of f01).
func TestEngineStepThrottledBeyondItsRetriesAfterAnotherLaneMovedRollsBack(t *testing.T) {
	for _, op := range []string{"PublishVersion", "UpdateAlias"} {
		t.Run(op, func(t *testing.T) { engineStepRollsBack(t, op) })
	}
}

func engineStepRollsBack(t *testing.T, op string) {
	e, in, pl, d := parService(t, 3, 1)
	d, _ = e.retryingClients(t, d)
	pl.hook = func(method, fn string) error {
		if method == op && fn == e.names["f01"] {
			return tooManyRequests()
		}
		return nil
	}
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, _ := s.Execute()
	e.requireRolledBack(t, res, 3)
}

// resume under the same fault: a blocked deploy finishes SUCCEEDED when the first N calls of every
// operation are throttled while it takes the turn, re-observes and moves the alias.
func TestResumeUnderThrottlingFinishesTheDeploy(t *testing.T) {
	for _, n := range []int{3, 11} {
		t.Run(fmt.Sprintf("first %d calls of each operation", n), func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
			e.blockHealth("a", "2")
			s, res, _ := execute(t, e, e.execInput(h, "x1"))
			if res.Status != model.OpBlocked {
				t.Fatalf("setup: %+v", res)
			}
			e.die(s)
			e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
			throttleFirst(e.lam, n)

			d, _ := e.retryingClients(t, e.execDeps())
			in, _ := e.resumeInput(t, h)
			rep, err := Resume(t.Context(), d, in)
			if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK {
				t.Fatalf("Resume: %v %+v", err, rep)
			}
			if v := e.aliasVersion(t, "a"); v != "2" {
				t.Fatalf("alias on %q", v)
			}
		})
	}
}

// The lease renewal writes DynamoDB through the store and nothing else: it cannot queue behind a Lambda call
// that waits in the Limiter or for a Retry-After. Pinned by what the renewer and the lease import.
func TestLeaseRenewalNeverDependsOnTheLimiter(t *testing.T) {
	for _, f := range []string{"renew.go", "../store/lease.go", "../store/lease_telemetry.go"} {
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(p, "ratelimit") || strings.Contains(p, "service/lambda") || strings.HasSuffix(p, "/awsclient") {
				t.Fatalf("%s imports %s: the renewal must not depend on the Lambda path or its Limiter", f, p)
			}
		}
	}
}
