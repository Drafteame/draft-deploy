package run

// T1d (DEV-852), chaos annex "4. Races on STATE", rows CH-04.1, CH-04.2 and
// CH-04.7 to CH-04.10, driven through the whole deploy (Deploy / Resume) on the
// fakes of the testkit. CH-04.3 to CH-04.6 are in
// internal/recovery/recover/chaos_state_races_test.go and the store-level half of
// every row is S7 (internal/recovery/store/race_test.go).
//
// Every test compares the race with a control: the same service and package
// deployed by ONE process alone. A loser (or a stopped decision) must leave
// exactly what the control leaves: the same Lambda mutations (so the loser made
// none), the same rows and the same baseline objects.

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// lambdaMutators are the methods of the Lambda fake that change AWS.
var lambdaMutators = []string{
	"CreateFunction", "DeleteFunction", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion",
	"CreateAlias", "UpdateAlias", "PutFunctionConcurrency", "DeleteFunctionConcurrency",
	"PutProvisionedConcurrencyConfig", "DeleteProvisionedConcurrencyConfig",
	"PutFunctionEventInvokeConfig", "DeleteFunctionEventInvokeConfig", "TagResource", "UntagResource",
}

// lambdaMutationCounts is how many times each mutating Lambda method was called.
func (e *env) lambdaMutationCounts() map[string]int {
	out := map[string]int{}
	for _, m := range lambdaMutators {
		if n := e.lam.CallCount(m); n > 0 {
			out[m] = n
		}
	}
	return out
}

// chaosOutcome is what a deploy leaves behind, compared with the control.
type chaosOutcome struct {
	mutations map[string]int
	rows      int
	objects   int
	state     model.State
}

func (e *env) chaosOutcome(t *testing.T) chaosOutcome {
	t.Helper()
	st := e.state(t)
	// The lease expiry and the baseline reference are not comparable between two environments.
	st.LeaseExpiresAt, st.BaselineRef, st.BaselineSHA256 = 0, "", ""
	return chaosOutcome{mutations: e.lambdaMutationCounts(), rows: e.ddb.Len(), objects: e.s3.ObjectCount(rBucket), state: st}
}

func (o chaosOutcome) require(t *testing.T, what string, want chaosOutcome) {
	t.Helper()
	if !maps.Equal(o.mutations, want.mutations) {
		t.Fatalf("%s: Lambda mutations = %v, the control made %v (a loser touched AWS, or a winner did too much)", what, o.mutations, want.mutations)
	}
	if o.rows != want.rows || o.objects != want.objects {
		t.Fatalf("%s: %d rows and %d objects, the control left %d and %d", what, o.rows, o.objects, want.rows, want.objects)
	}
	if o.state.Availability != want.state.Availability || o.state.Generation != want.state.Generation || o.state.LeaseEpoch != want.state.LeaseEpoch ||
		o.state.ActiveOperationID != want.state.ActiveOperationID || o.state.LeaseOwner != want.state.LeaseOwner {
		t.Fatalf("%s: STATE = %+v, the control left %+v", what, o.state, want.state)
	}
}

// chaosControl deploys the packages alone (one process) on a fresh environment
// built by setup and returns what it left.
func chaosControl(t *testing.T, setup func(*env) string, requestID string) chaosOutcome {
	t.Helper()
	e := newEnv(t)
	h := setup(e)
	in := e.execInput(h, "control")
	in.RequestID = requestID
	rep, err := Deploy(t.Context(), e.execDeps(), in)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("control deploy: %v (%+v)", err, rep)
	}
	return e.chaosOutcome(t)
}

// seededOneFunction is a migrated service with function a, generation 1, and a
// package for generation 1 whose code differs (so the deploy mutates Lambda).
func seededOneFunction(code string) func(*env) string {
	return func(e *env) string {
		e.serverlessFn("a", "code-a")
		e.seedService()
		return e.uploadPkg(i64(1), pkgFn{key: "a", code: code})
	}
}

// writeGate holds the first n writes that reach DynamoDB until all n have
// arrived, then lets them go together. Reads are never held, so every process
// has read (consistently) before any of them writes: they all decide from the same
// photograph of the table and the loser can only be stopped by the conditional
// write, not by a pre-check that saw the winner.
type writeGate struct {
	awsapi.DynamoDB
	n       int
	mu      sync.Mutex
	arrived int
	open    chan struct{}
}

func newWriteGate(inner awsapi.DynamoDB, n int) *writeGate {
	return &writeGate{DynamoDB: inner, n: n, open: make(chan struct{})}
}

// wait blocks the first n writes; a write that never gets company fails the test
// instead of hanging it.
func (g *writeGate) wait(ctx context.Context) error {
	g.mu.Lock()
	if g.arrived >= g.n {
		g.mu.Unlock()
		return nil
	}
	g.arrived++
	if g.arrived == g.n {
		close(g.open)
	}
	g.mu.Unlock()
	select {
	case <-g.open:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return errors.New("write gate: the other process never reached its write")
	}
}

func (g *writeGate) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.DynamoDB.PutItem(ctx, in, o...)
}

func (g *writeGate) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.DynamoDB.UpdateItem(ctx, in, o...)
}

func (g *writeGate) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if err := g.wait(ctx); err != nil {
		return nil, err
	}
	return g.DynamoDB.TransactWriteItems(ctx, in, o...)
}

// racers runs Deploy for every id at the same time on the same environment, with
// their first writes held at a writeGate (see there) so they really collide.
func (e *env) racers(h string, requestID string, ids ...string) ([]Report, []error) {
	gate := newWriteGate(e.flaky, len(ids))
	reps := make([]Report, len(ids))
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := e.execDeps()
			st, err := store.New(gate, rTable, store.WithClock(e.clk.Now)) // one Store per process: each has its own write gate
			if err != nil {
				e.t.Error(err)
				return
			}
			d.Store = st
			in := e.execInput(h, id)
			in.RequestID = requestID
			reps[i], errs[i] = Deploy(e.t.Context(), d, in)
		}()
	}
	wg.Wait()
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.arrived != len(ids) {
		e.t.Fatalf("only %d of %d processes reached their first write: the collision did not happen", gate.arrived, len(ids))
	}
	return reps, errs
}

// splitWinner requires exactly one run that closed SUCCEEDED and returns its
// index and the other's.
func splitWinner(t *testing.T, reps []Report, errs []error) (win, lose int) {
	t.Helper()
	n := 0
	for i := range reps {
		if errs[i] == nil && reps[i].ExitCode == ExitOK && reps[i].Result == string(model.OpSucceeded) {
			win, n = i, n+1
		}
	}
	if n != 1 {
		t.Fatalf("exactly one deploy must close SUCCEEDED, got %d: %+v %v", n, reps, errs)
	}
	return win, 1 - win
}

// requireBusy: the loser stopped as "service busy": error, report and exit code.
func requireBusy(t *testing.T, rep Report, err error) *BusyError {
	t.Helper()
	var busy *BusyError
	if !errors.Is(err, ErrBusy) || !errors.As(err, &busy) {
		t.Fatalf("loser err = %v, want ErrBusy", err)
	}
	if rep.ExitCode != ExitBusy || rep.Result != "BUSY" {
		t.Fatalf("loser report = %+v, want BUSY with exit code %d", rep, ExitBusy)
	}
	return busy
}

// CH-04.1: two deploys read AVAILABLE and both write "BUSY if still AVAILABLE":
// one reserves, the other is rejected. Only the winner touches Lambda.
func TestChaos_CH04_1_two_deploys_reserve_at_once(t *testing.T) {
	want := chaosControl(t, seededOneFunction("code-a2"), "")

	e := newEnv(t)
	h := seededOneFunction("code-a2")(e)
	reps, errs := e.racers(h, "", "x1", "x2")
	win, lose := splitWinner(t, reps, errs)
	// The loser is told the service is busy, or, when the winner had already closed by the time the loser looked again,
	// that its package is stale (the generation moved): either way it stopped before any effect, and the outcome check
	// below proves that only the winner touched Lambda.
	if errors.Is(errs[lose], planner.ErrStalePackage) {
		if reps[lose].ExitCode == ExitOK {
			t.Fatalf("loser report = %+v, a stale package must not exit 0", reps[lose])
		}
	} else {
		requireBusy(t, reps[lose], errs[lose])
	}
	if reps[win].ClosedGeneration != 2 {
		t.Fatalf("winner report = %+v, want generation 2", reps[win])
	}
	e.chaosOutcome(t).require(t, "two deploys at once", want)
	if st := e.state(t); st.LeaseEpoch != 1 || st.Generation != 2 || st.Availability != model.AvailabilityAvailable {
		t.Fatalf("STATE = %+v, want AVAILABLE at generation 2 and a lease taken once (epoch 1)", st)
	}
}

// CH-04.2: another deploy closes between the moment the plan was made and the
// reservation. The reservation also requires generation = baseGeneration: it does
// not match and it is refused, with no Lambda mutation by the stale deploy.
func TestChaos_CH04_2_another_deploy_closes_between_plan_and_reservation(t *testing.T) {
	t.Run("another deploy runs and closes in between", func(t *testing.T) {
		// The control is the deploy that gets in: the package of the other deploy, alone.
		// The package of the stale deploy is uploaded too (prepare ran for both): same objects in the bucket.
		want := chaosControl(t, func(e *env) string {
			e.serverlessFn("a", "code-a")
			e.seedService()
			e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-stale"})
			return e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-other"})
		}, "")

		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		stale := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-stale"})
		other := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-other"})
		// The stale deploy read STATE (AVAILABLE, generation 1); the other one now runs a whole deploy.
		e.flaky.afterStateRead(func() {
			rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(other, "other"))
			if err != nil || rep.ExitCode != ExitOK {
				t.Errorf("the other deploy: %v (%+v)", err, rep)
			}
		})
		rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(stale, "stale"))
		var sp *planner.StalePackageError
		if !errors.As(err, &sp) || sp.Base != 1 || sp.Current != 2 {
			t.Fatalf("err = %v, want the stale package (base 1, current 2)", err)
		}
		if rep.ExitCode != ExitFailed || rep.Result != "FAILED" {
			t.Fatalf("report = %+v, want FAILED with exit code %d (reauthorize is the way out)", rep, ExitFailed)
		}
		e.chaosOutcome(t).require(t, "stale package", want)
		if st := e.state(t); st.Generation != 2 || st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" {
			t.Fatalf("STATE = %+v, want the other deploy's generation 2, free", st)
		}
	})

	// The generation moves while the fence (owner and epoch) does not: only the generation condition of the
	// reservation can stop it. Nothing may be written or mutated.
	t.Run("the generation moves under an unchanged fence", func(t *testing.T) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		stale := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-stale"})
		rows, objects, mutBefore := e.ddb.Len(), e.s3.ObjectCount(rBucket), e.lambdaMutationCounts()
		e.flaky.afterStateRead(func() {
			st := e.state(t)
			if err := e.store.Do(t.Context(), store.UpdateState(rPK, store.Fence{Owner: st.LeaseOwner, Epoch: st.LeaseEpoch}, []store.Change{store.Set("generation", int64(2))})); err != nil {
				t.Errorf("moving the generation: %v", err)
			}
		})
		rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(stale, "stale"))
		var sp *planner.StalePackageError
		if !errors.As(err, &sp) || sp.Base != 1 || sp.Current != 2 || rep.ExitCode != ExitFailed {
			t.Fatalf("Deploy = %+v, %v; want the stale package (base 1, current 2) with exit code %d", rep, err, ExitFailed)
		}
		if m := e.lambdaMutationCounts(); !maps.Equal(m, mutBefore) {
			t.Fatalf("the stale deploy mutated Lambda: %v -> %v", mutBefore, m)
		}
		if e.ddb.Len() != rows || e.s3.ObjectCount(rBucket) != objects {
			t.Fatalf("the stale deploy wrote rows or objects: %d -> %d rows", rows, e.ddb.Len())
		}
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Generation != 2 {
			t.Fatalf("STATE = %+v, want it free", st)
		}
	})
}

// CH-04.7: the answer of a conditional write that WAS applied is lost. The retry
// sees the condition failed, but the row says the owner and the turn are ours:
// the deploy goes on instead of leaving the service busy until the lease expires.
func TestChaos_CH04_7_lost_response_of_an_applied_conditional_write(t *testing.T) {
	want := chaosControl(t, seededOneFunction("code-a2"), "")

	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	h := seededOneFunction("code-a2")(e)
	e.flaky.loseTransactAnswers(1) // the reservation is applied, its answer is a timeout
	rep, err := Deploy(ctx, e.execDeps(), e.execInput(h, "x1"))
	if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy = %+v, %v: the lost answer must not make the process give up its own reservation", rep, err)
	}
	e.chaosOutcome(t).require(t, "lost answer", want)
	sp := rec.One(t, telemetry.SpanLeaseAcquire)
	sp.RequireAttr(t, "lease.outcome", "acquired")
	sp.RequireAttr(t, "db.own_write", true)
	sp.RequireAttr(t, "db.condition_failed", true)
}

// CH-04.8: two re-runs of the same request at once. Both try to create REQUEST
// "if it does not exist": one creates it, the other finds it and ends saying the
// deploy is already running (or already done), without deploying a second time.
func TestChaos_CH04_8_two_reruns_of_the_same_request(t *testing.T) {
	const request = "req-chaos-0408"
	want := chaosControl(t, seededOneFunction("code-a2"), request)

	e := newEnv(t)
	h := seededOneFunction("code-a2")(e)
	reps, errs := e.racers(h, request, "x1", "x2")
	win, lose := splitWinnerOrAlreadyDone(t, reps, errs)
	if reps[win].OperationID == "" {
		t.Fatalf("winner report = %+v", reps[win])
	}
	// The loser names the winner's operation: "already running in run X" or the finished one.
	if reps[lose].OperationID != reps[win].OperationID {
		t.Fatalf("loser reports operation %q, the winner's is %q", reps[lose].OperationID, reps[win].OperationID)
	}
	e.chaosOutcome(t).require(t, "two re-runs", want) // one OP, one REQUEST, one set of steps, one set of Lambda calls
	req, err := e.store.GetRequest(t.Context(), rPK, store.RequestHash(request))
	if err != nil || req.OperationID != reps[win].OperationID {
		t.Fatalf("REQUEST = %+v (%v), want it to point at the winner's operation", req, err)
	}
}

// splitWinnerOrAlreadyDone: one deploy closes SUCCEEDED and the other did not
// deploy: it either answers BUSY ("already running in run X") or, if the winner
// had already finished, reports that very operation as done.
func splitWinnerOrAlreadyDone(t *testing.T, reps []Report, errs []error) (win, lose int) {
	t.Helper()
	for i := range reps {
		if errs[i] == nil && reps[i].ExitCode == ExitOK {
			j := 1 - i
			if errors.Is(errs[j], ErrBusy) {
				requireBusy(t, reps[j], errs[j])
				return i, j
			}
			if errs[j] == nil && reps[j].ExitCode == ExitOK && reps[j].OperationID == reps[i].OperationID {
				return i, j
			}
		}
	}
	t.Fatalf("want one deploy that closed and one that answered busy or already done: %+v %v", reps, errs)
	return 0, 0
}

// CH-04.9: two first deploys of a freshly migrated service. Both see no STATE.
// The onboarding creates STATE already reserved and only then touches AWS (alias,
// baseline): only one creates it and the other is told the service is busy.
func TestChaos_CH04_9_two_first_deploys_of_a_new_service(t *testing.T) {
	setup := func(e *env) string {
		e.serverlessFn("a", "code-a")
		e.serverlessFn("b", "code-b")
		e.realSHA = true // the observation reports real code hashes, as AWS does for code that came from S3
		return e.uploadPkg(nil, pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
	}
	want := chaosControl(t, setup, "")

	e := newEnv(t)
	h := setup(e)
	reps, errs := e.racers(h, "", "x1", "x2")
	win, lose := splitWinner(t, reps, errs)
	// The loser is told the service is busy, one of two ways depending on how far it got when the winner
	// reserved: a busy STATE (ErrBusy) or the lost onboarding reservation (ErrOnboardBusy). Both are BUSY, exit 5.
	switch {
	case errors.Is(errs[lose], ErrBusy):
		requireBusy(t, reps[lose], errs[lose])
	case errors.Is(errs[lose], ErrOnboardBusy):
		if rep := reps[lose]; rep.ExitCode != ExitBusy || rep.Result != "BUSY" {
			t.Fatalf("loser report = %+v, want BUSY with exit code %d", rep, ExitBusy)
		}
	default:
		t.Fatalf("loser = %+v, %v; want a busy answer", reps[lose], errs[lose])
	}
	e.chaosOutcome(t).require(t, "two first deploys", want) // AWS and baseline 1 touched once
	st := e.state(t)
	if st.Generation != 2 || st.Availability != model.AvailabilityAvailable || reps[win].ClosedGeneration != 2 {
		t.Fatalf("STATE = %+v, report %+v: want onboarding (generation 1) and one deploy (generation 2)", st, reps[win])
	}
	op0 := e.op(t, store.OnboardOpID)
	if op0.Kind != model.OpKindOnboard || op0.Status != model.OpAdopted {
		t.Fatalf("OP#op-0 = %+v, want one finished onboarding", op0)
	}
}

// CH-04.10: the onboarding dies after reserving STATE (BUSY, op-0 with no row,
// generation 0). Nobody else gets in, status says "onboarding interrupted", and
// resume takes the turn, redoes the idempotent steps, adopts the existing
// baseline 1 (it is never written again) and closes.
func TestChaos_CH04_10_onboarding_dies_after_reserving(t *testing.T) {
	for name, progress := range map[string]int{"died after reserving": 0, "died after the baseline": 2} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			h := e.uploadPkg(nil, pkgFn{key: "a", code: "code-a"})
			e.onboardingDiedAfter(t, progress)
			mutBefore := e.lambdaMutationCounts()
			stBefore := e.state(t)

			// Nobody else enters: a deploy answers busy and touches neither Lambda nor STATE.
			rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "other"))
			requireBusy(t, rep, err)
			if !maps.Equal(e.lambdaMutationCounts(), mutBefore) {
				t.Fatalf("the blocked deploy mutated Lambda: %v -> %v", mutBefore, e.lambdaMutationCounts())
			}
			if st := e.state(t); st != stBefore {
				t.Fatalf("the blocked deploy changed STATE: %+v -> %+v", stBefore, st)
			}
			// status says it is an interrupted onboarding and names the command.
			sr, err := recover.NewStatusReader(e.store, nil, rTable, e.clk.Now).Service(t.Context(), recover.StatusRequest{Account: rAccount, Region: rRegion, Service: rService, Stage: rStage})
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := sr.WriteText(&out, e.clk.Now()); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); !strings.Contains(got, "Onboarding:   interrupted") || !strings.Contains(got, "draft-deploy resume") {
				t.Fatalf("status:\n%s", got)
			}

			in, _ := e.resumeInput(t, h)
			rres, err := Resume(t.Context(), e.execDeps(), in)
			if err != nil || rres.Result != "ADOPTED" || rres.ExitCode != ExitNotDeployed || rres.ClosedGeneration != 1 {
				t.Fatalf("Resume = %+v, %v", rres, err)
			}
			st := e.state(t)
			if st.Availability != model.AvailabilityAvailable || st.Generation != 1 || st.LeaseEpoch != 2 || st.ActiveOperationID != "" || st.LeaseOwner != "" {
				t.Fatalf("STATE = %+v, want AVAILABLE at generation 1 with the takeover's epoch 2", st)
			}
			if op := e.op(t, store.OnboardOpID); op.Kind != model.OpKindOnboard || op.Status != model.OpAdopted || op.ClosedGeneration != 1 {
				t.Fatalf("OP#op-0 = %+v", op)
			}
			// Baseline 1 exists once however far the dead process got (write-once, content-addressed).
			key := baseline.Key(rService, rStage, model.OnboardGeneration, st.BaselineSHA256)
			if got := e.baselineWrites(key); got != 1 {
				t.Fatalf("baseline 1 was written %d time(s), want 1", got)
			}
			// The live alias was created once: resume never moves an existing one.
			if got := e.lam.CallCount("CreateAlias"); got != 1 {
				t.Fatalf("CreateAlias called %d times, want 1", got)
			}
			if out, err := e.lam.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: ptr(e.names["a"])}); err != nil || len(out.Versions) != 2 {
				t.Fatalf("versions of a = %v (%v), want $LATEST and one published version", out, err)
			}
		})
	}
}
