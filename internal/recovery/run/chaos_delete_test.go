package run

// Chaos tests of PLAN Annex A section 10, "Deleting functions" (CH-10.1), and of the exits an
// operator has when a plan that deletes functions is cut (T1j, DEV-858).
//
// The delete is the one irreversible step of a deploy: a function that was deleted cannot come
// back. These tests drive the whole deploy (Run + Execute, then Resume / Rollback / Adopt)
// against the fakes of B1 and kill the process at the exact points around DeleteFunction: a
// double wraps the fake Lambda and panics (a process that is killed: nothing after it runs)
// before the call reaches AWS, or right after AWS applied it. The traffic is the alias of the
// surviving functions in the fake Lambda; the existence of the deleted functions is read from
// the fake too, never from the report.
//
// What the code does with a cut plan (the accepted H3 decision): when the cut left a step that
// resume has to close FAILED (a re-executable step, or the delete itself that AWS never
// received), X5 refuses a delete behind a ledger with a FAILED step. Resume does not replay: it
// says so before it runs any step and the service stays BLOCKED. The exits are `rollback`
// (--accept-irreversible when a function was already deleted) or `adopt`.
//
// DIVERGES from Annex A CH-10.1: the Annex expects the block only "near the delete". The accepted H3
// behavior is wider: any cut at a re-executable step before the validation, in a plan that deletes,
// with a FAILED close, leaves the service BLOCKED (the delete is refused behind a FAILED step). The
// exit is `rollback --accept-irreversible` or `adopt`; see also the split-alias refusal of adopt in
// chaos_delete_faultinject_test.go, which leaves `rollback` as the only exit of that cut.

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	rcv "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// cdlDeath is how a test kills the process: a panic that nothing but the test recovers. Nothing
// after it runs (no block is written, nothing is restored), as for a process that is killed.
type cdlDeath struct{ at string }

// cdlLambda wraps the Lambda client of a process. beforeDelete runs before DeleteFunction reaches
// AWS, afterDelete runs after AWS applied it (the response is lost to the caller when it panics).
// lostAnswer makes the call return a timeout AFTER AWS applied it.
type cdlLambda struct {
	awsapi.Lambda
	beforeDelete func(name string)
	afterDelete  func(name string)
	lostAnswer   bool
	calls        *atomic.Int32 // DeleteFunction calls that reached this wrapper
}

func (l cdlLambda) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	if l.calls != nil {
		l.calls.Add(1)
	}
	name := aws.ToString(in.FunctionName)
	if l.beforeDelete != nil {
		l.beforeDelete(name)
	}
	out, err := l.Lambda.DeleteFunction(ctx, in, o...)
	if err == nil && l.afterDelete != nil {
		l.afterDelete(name)
	}
	if err == nil && l.lostAnswer {
		return nil, context.DeadlineExceeded
	}
	return out, err
}

// cdlDeps is shaDeps-like deps (the observation of the real code hash is what makes "unchanged"
// possible) whose Lambda client is wrapped by wrap.
func (e *env) cdlDeps(wrap func(awsapi.Lambda) awsapi.Lambda) Deps {
	d := e.execDeps()
	lam := d.Clients.Lambda
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		snap, err := observe.Observe(ctx, lam, aliasName, targets)
		for k, fs := range snap.Functions {
			if fs.Exists {
				fs.Latest = fs.Published
				fs.Latest.EphemeralStorageMB, fs.Latest.Tracing = 512, "PassThrough"
				if len(fs.Latest.Architectures) == 0 {
					fs.Latest.Architectures = []string{"arm64"}
				}
				snap.Functions[k] = fs
			}
		}
		return snap, err
	}
	if wrap != nil {
		d.Clients.Lambda = wrap(d.Clients.Lambda)
	}
	return d
}

// cdlScenario is a service of the survivor "a" (new code in the package) and the functions that
// left the package: they are deleted after the whole service was validated.
func cdlScenario(t *testing.T, gone ...string) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	for _, g := range gone {
		e.serverlessFn(g, "code-"+g)
	}
	e.seedService()
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
}

// cdlDies runs the deploy until the process dies (the panic of a double). It returns the session
// (already finished and with its lease expired) and the operation. It fails when nothing killed it.
func cdlDies(t *testing.T, e *env, wrap func(awsapi.Lambda) awsapi.Lambda, h string) (opID string) {
	t.Helper()
	s, err := Run(t.Context(), e.cdlDeps(wrap), e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	died := func() (died bool) {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(cdlDeath); !ok {
					panic(r)
				}
				died = true
			}
		}()
		_, _ = s.Execute()
		return false
	}()
	if !died {
		t.Fatal("the process was never killed: the scenario proves nothing")
	}
	e.die(s)
	return s.r.opID
}

func (e *env) cdlExists(t *testing.T, key string) bool {
	t.Helper()
	_, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(e.names[key])})
	if err == nil {
		return true
	}
	var nf *lambdatypes.ResourceNotFoundException
	if !errors.As(err, &nf) {
		t.Fatalf("GetFunction %s: %v", key, err)
	}
	return false
}

// cdlOutcome is what a deploy leaves, as `status` would read it and as the fake Lambda holds it.
type cdlOutcome struct {
	Exists       map[string]bool
	AliasVersion string
	Status       model.OpStatus
	Generation   int64
	Availability model.Availability
	ActiveOp     string
	Baseline     map[string]string // function key -> version its baseline serves
}

func (e *env) cdlOutcome(t *testing.T, opID string, keys ...string) cdlOutcome {
	t.Helper()
	st := e.state(t)
	o := cdlOutcome{Exists: map[string]bool{}, AliasVersion: e.aliasVersion(t, "a"), Status: e.op(t, opID).Status,
		Generation: st.Generation, Availability: st.Availability, ActiveOp: st.ActiveOperationID, Baseline: map[string]string{}}
	for _, k := range keys {
		o.Exists[k] = e.cdlExists(t, k)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, refOf(st))
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	for k, fs := range doc.Snapshot.Functions {
		o.Baseline[k] = servedVersion(fs)
	}
	return o
}

// cdlControl is the same deploy with no cut in a single process.
func cdlControl(t *testing.T, gone ...string) cdlOutcome {
	t.Helper()
	e, h := cdlScenario(t, gone...)
	s, err := Run(t.Context(), e.cdlDeps(nil), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("the uncut deploy: %v (%+v)", err, res)
	}
	return e.cdlOutcome(t, res.OpID, append([]string{"a"}, gone...)...)
}

// cdlStepOf returns the DELETE_FUNCTION row of a function.
func (e *env) cdlDeleteRow(t *testing.T, opID, key string) model.Step {
	t.Helper()
	for _, r := range e.steps(t, opID) {
		if r.Kind == model.StepDeleteFunction && r.Function == e.names[key] {
			return r
		}
	}
	t.Fatalf("operation %s has no DELETE_FUNCTION of %s: %v", opID, key, stepKinds(e.steps(t, opID)))
	return model.Step{}
}

func (e *env) cdlRollbackDeps(gh *fakes.GitHub) rcv.RollbackDeps {
	return rcv.RollbackDeps{
		Store: e.store, Baseline: e.bl, GitHub: gh,
		Clients: rcv.RollbackClients{Lambda: e.lam, Invoker: e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: stubLister{}},
		Sleep:   e.clk.Sleep,
	}
}

func (e *env) cdlRollbackInput(accept bool) rcv.RollbackInput {
	return rcv.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo,
		Owner: resumeOwner(e.t), SkipHealthcheck: true, AcceptIrreversible: accept}
}

func (e *env) cdlGitHub() *fakes.GitHub {
	gh := fakes.NewGitHub()
	gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
	return gh
}

func (e *env) cdlAdopt(t *testing.T) (rcv.AdoptResult, error) {
	t.Helper()
	live := cdlLiveTargets(e)
	return rcv.RunAdopt(t.Context(), rcv.AdoptRunDeps{
		AdoptDeps: rcv.AdoptDeps{
			Store: e.store, Baseline: e.bl, Sleep: e.clk.Sleep,
			Observe: func(ctx context.Context, _ []observe.Target) (model.Snapshot, error) {
				return observe.Observe(ctx, e.lam, "live", live())
			},
			PackageFunctions: func(context.Context, string) ([]observe.Target, error) { return live(), nil },
		},
		GitHub: e.cdlGitHub(),
	}, rcv.AdoptRequest{PK: rPK, Service: rService, Stage: rStage, Alias: "live", Actor: "oncall", Reason: "chaos: adopt what AWS holds",
		Repo: resumeRepo, Owner: resumeOwner(t), Sleep: e.clk.Sleep})
}

// cdlLiveTargets are the functions that still exist in AWS (adopt observes what is there).
func cdlLiveTargets(e *env) func() []observe.Target {
	return func() []observe.Target {
		var out []observe.Target
		for k, n := range e.names {
			if _, err := e.lam.GetFunction(e.t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(n)}); err == nil {
				out = append(out, observe.Target{Key: k, Name: n})
			}
		}
		return out
	}
}

// CH-10.1, the row: the process dies during a delete, after AWS applied it and before the step
// was confirmed. On resume the function is already gone: the step is CONFIRMED by reading AWS
// (DeleteFunction is not sent again), the deploy ends as the same deploy with no cut, and the
// service is free with a baseline that does not list the function.
func TestChaos_CH10_1_DeathAfterTheDeleteAppliedResumeConfirmsTheStep(t *testing.T) {
	want := cdlControl(t, "old")
	e, h := cdlScenario(t, "old")
	var calls atomic.Int32
	opID := cdlDies(t, e, func(l awsapi.Lambda) awsapi.Lambda {
		return cdlLambda{Lambda: l, calls: &calls, afterDelete: func(string) { panic(cdlDeath{"after DeleteFunction"}) }}
	}, h)

	// What the dead process left: AWS has no function, the ledger still says "about to delete".
	if e.cdlExists(t, "old") {
		t.Fatal("setup: the delete did not reach AWS")
	}
	if row := e.cdlDeleteRow(t, opID, "old"); row.Status != model.StepIntent {
		t.Fatalf("setup: DELETE_FUNCTION is %s, want the INTENT the dead process left", row.Status)
	}
	if st := e.state(t); st.Availability != model.AvailabilityBusy || st.ActiveOperationID != opID {
		t.Fatalf("setup: state = %+v", st)
	}
	if e.aliasVersion(t, "a") != "2" {
		t.Fatalf("setup: the survivor serves %s, want the validated new version 2", e.aliasVersion(t, "a"))
	}
	deletes := e.lam.CallCount("DeleteFunction")

	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.cdlDeps(nil), in)

	if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rep.OperationID != opID {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	row := e.cdlDeleteRow(t, opID, "old")
	if row.Status != model.StepConfirmed {
		t.Fatalf("DELETE_FUNCTION is %s, want CONFIRMED by what AWS says", row.Status)
	}
	if n := e.lam.CallCount("DeleteFunction"); n != deletes {
		t.Fatalf("DeleteFunction was sent %d more time(s) on resume: a confirmed step is not repeated", n-deletes)
	}
	if got := e.cdlOutcome(t, opID, "a", "old"); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the death and the resume\n got %+v\nwant %+v", got, want)
	}
	for _, r := range e.steps(t, opID) {
		if r.Status == model.StepIntent || r.Status == model.StepUnknown {
			t.Fatalf("step %s (%s) is still %s", r.SK, r.Kind, r.Status)
		}
	}
}

// CH-10.1, the answer is lost instead of the process: AWS applied the delete and the caller gets
// a timeout. Nobody dies: the engine reads AWS, finds the function gone and confirms the step, so
// the deploy ends SUCCEEDED in one process and DeleteFunction is sent once.
func TestChaos_CH10_1_LostDeleteResponseIsConfirmedWithoutSendingItAgain(t *testing.T) {
	want := cdlControl(t, "old")
	e, h := cdlScenario(t, "old")
	var calls atomic.Int32
	rep, err := Deploy(t.Context(), e.cdlDeps(func(l awsapi.Lambda) awsapi.Lambda {
		return cdlLambda{Lambda: l, calls: &calls, lostAnswer: true}
	}), e.execInput(h, "x1"))

	if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK {
		t.Fatalf("Deploy: %v (%+v)", err, rep)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("DeleteFunction was sent %d times, want once", n)
	}
	if row := e.cdlDeleteRow(t, rep.OperationID, "old"); row.Status != model.StepConfirmed {
		t.Fatalf("DELETE_FUNCTION is %s, want CONFIRMED", row.Status)
	}
	if got := e.cdlOutcome(t, rep.OperationID, "a", "old"); !reflect.DeepEqual(got, want) {
		t.Fatalf("outcome\n got %+v\nwant %+v", got, want)
	}
}

// CH-10.1, the delete never reached AWS: the process dies after the INTENT and before the call.
// The function is still there. Resume reads AWS ("not applied"), closes the step FAILED and, since X5
// refuses a delete behind a FAILED step, says so BEFORE running anything: the service stays
// BLOCKED (the accepted H3 decision), the function is NOT deleted, the survivor keeps the validated
// version and nothing else was sent to AWS.
func TestChaos_CH10_1_DeathBeforeTheDeleteCallResumeBlocksAndDeletesNothing(t *testing.T) {
	e, h := cdlScenario(t, "old")
	opID := cdlDies(t, e, func(l awsapi.Lambda) awsapi.Lambda {
		return cdlLambda{Lambda: l, beforeDelete: func(string) { panic(cdlDeath{"before DeleteFunction"}) }}
	}, h)
	if !e.cdlExists(t, "old") {
		t.Fatal("setup: the function is gone")
	}
	mut := e.mutations()

	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.cdlDeps(nil), in)

	var nc *LedgerNotCleanError
	if !errors.As(err, &nc) || rep.Result != "BLOCKED" || rep.Reason != string(model.BlockCheckFailed) || rep.OperationID != opID {
		t.Fatalf("Resume: %v (%+v), want BLOCKED (check_failed) for the FAILED delete behind the ledger", err, rep)
	}
	if row := e.cdlDeleteRow(t, opID, "old"); row.Status != model.StepFailed || nc.Step != stepSeq(row) {
		t.Fatalf("DELETE_FUNCTION = %+v, want FAILED and the one the block names (%d)", row, nc.Step)
	}
	e.requireNoWrite(t, mut, "a resume that blocks")
	if !e.cdlExists(t, "old") {
		t.Fatal("the function was deleted by a resume that blocked")
	}
	if v := e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("the survivor serves %q, want 2: resume must not move traffic when it blocks", v)
	}
	st := e.state(t)
	if st.Availability != model.AvailabilityBlocked || st.ActiveOperationID != opID || st.Generation != 1 {
		t.Fatalf("state = %+v, want BLOCKED on the operation at generation 1", st)
	}
	if op := e.op(t, opID); op.Status != model.OpBlocked || op.BlockedStep != nc.Step {
		t.Fatalf("op = %+v", op)
	}
}

// cdlTwoDeletesBlocked leaves the H3 situation with an irreversible step behind it: the plan
// deletes "old1" and "old2" (in this order); the first delete is confirmed (AWS lost old1) and the
// process dies before the second one reaches AWS. Resume blocks (see the test above), so the service
// is BLOCKED with one function already gone for good and one still there.
func cdlTwoDeletesBlocked(t *testing.T) (e *env, h, opID string) {
	t.Helper()
	e, h = cdlScenario(t, "old1", "old2")
	opID = cdlDies(t, e, func(l awsapi.Lambda) awsapi.Lambda {
		return cdlLambda{Lambda: l, beforeDelete: func(name string) {
			if name == rService+"-"+rStage+"-old2" {
				panic(cdlDeath{"before the second DeleteFunction"})
			}
		}}
	}, h)
	if e.cdlExists(t, "old1") || !e.cdlExists(t, "old2") {
		t.Fatal("setup: want old1 gone and old2 still there")
	}
	if r1, r2 := e.cdlDeleteRow(t, opID, "old1"), e.cdlDeleteRow(t, opID, "old2"); r1.Status != model.StepConfirmed || r2.Status != model.StepIntent {
		t.Fatalf("setup: delete rows %s / %s, want CONFIRMED / INTENT", r1.Status, r2.Status)
	}
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.cdlDeps(nil), in)
	var nc *LedgerNotCleanError
	if !errors.As(err, &nc) || rep.Result != "BLOCKED" {
		t.Fatalf("setup: Resume: %v (%+v), want BLOCKED", err, rep)
	}
	return e, h, opID
}

// CH-10.1 + H3, exit by rollback: the blocked service has a function that was deleted for good, so
// `rollback` refuses without --accept-irreversible, names the function and changes NOTHING (not AWS,
// not STATE). With the flag it puts the survivor back on the previous version, does not delete
// (or try to recreate) anything, says what cannot come back, and closes ROLLED_BACK with a baseline
// that lists what exists: the survivor on version 1 and the function that was never deleted.
func TestChaos_CH10_1_BlockedDeletePlanExitsByRollbackOnlyWithAcceptIrreversible(t *testing.T) {
	e, _, opID := cdlTwoDeletesBlocked(t)
	before, mut, rows, creates := e.state(t), e.mutations(), e.ddb.Len(), e.lam.CallCount("CreateFunction")

	_, err := rcv.Rollback(t.Context(), e.cdlRollbackDeps(e.cdlGitHub()), e.cdlRollbackInput(false))
	var ie *rcv.IrreversibleError
	if !errors.Is(err, rcv.ErrRollbackIrreversible) || !errors.As(err, &ie) || !reflect.DeepEqual(ie.Functions, []string{e.names["old1"]}) {
		t.Fatalf("rollback without the flag: %v, want the irreversible refusal naming only the deleted function", err)
	}
	e.requireNoWrite(t, mut, "a refused rollback")
	if n := e.ddb.Len(); n != rows {
		t.Fatalf("a refused rollback added %d row(s) to the table", n-rows)
	}
	if after := e.state(t); after != before {
		t.Fatalf("STATE changed: %+v -> %+v", before, after)
	}

	res, err := rcv.Rollback(t.Context(), e.cdlRollbackDeps(e.cdlGitHub()), e.cdlRollbackInput(true))
	if err != nil || res.Status != model.OpRolledBack || res.OpID != opID {
		t.Fatalf("rollback with the flag: %v (%+v)", err, res)
	}
	got := e.cdlOutcome(t, opID, "a", "old1", "old2")
	want := cdlOutcome{
		Exists: map[string]bool{"a": true, "old1": false, "old2": true}, AliasVersion: "1", Status: model.OpRolledBack,
		Generation: 2, Availability: model.AvailabilityAvailable, ActiveOp: "",
		Baseline: map[string]string{"a": "1", "old2": servedVersionOf(t, e, "old2")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after the rollback\n got %+v\nwant %+v", got, want)
	}
	if n := e.lam.CallCount("DeleteFunction"); n != 1 {
		t.Fatalf("DeleteFunction was sent %d times in total: rollback must not delete a function it did not create", n)
	}
	if n := e.lam.CallCount("CreateFunction"); n != creates {
		t.Fatalf("CreateFunction was sent %d times: rollback must not recreate a deleted function", n-creates)
	}
	if !containsWarning(res.Warnings, "cannot come back: "+e.names["old1"]) {
		t.Fatalf("warnings = %v, want the one that says old1 cannot come back", res.Warnings)
	}
}

// CH-10.1 + H3, exit by adopt: what AWS holds becomes the baseline. The survivor on its validated
// new version, the function that is still there and not the deleted one; ADOPTED, free, generation + 1,
// and nothing in AWS is touched.
func TestChaos_CH10_1_BlockedDeletePlanExitsByAdoptRecordingWhatAWSHolds(t *testing.T) {
	e, _, opID := cdlTwoDeletesBlocked(t)
	mut := e.mutations()

	res, err := e.cdlAdopt(t)

	if err != nil || res.Free || res.OperationID != opID || res.Generation != 2 {
		t.Fatalf("adopt: %v (%+v)", err, res)
	}
	e.requireNoWrite(t, mut, "adopt")
	got := e.cdlOutcome(t, opID, "a", "old1", "old2")
	want := cdlOutcome{
		Exists: map[string]bool{"a": true, "old1": false, "old2": true}, AliasVersion: "2", Status: model.OpAdopted,
		Generation: 2, Availability: model.AvailabilityAvailable, ActiveOp: "",
		Baseline: map[string]string{"a": "2", "old2": servedVersionOf(t, e, "old2")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after adopt\n got %+v\nwant %+v", got, want)
	}
}

// CH-10.1, the irreversible step is counted even when it is not confirmed. The process dies after
// AWS applied the delete (the row is INTENT: it MAY have gone through). Somebody runs `rollback`
// instead of resume: it refuses without --accept-irreversible (it cannot rule out that the function
// is gone), and nothing changes. A refused rollback does not delete, restore or write.
func TestChaos_CH10_1_RollbackAfterADeathMidDeleteTreatsTheOpenDeleteAsIrreversible(t *testing.T) {
	e, h := cdlScenario(t, "old")
	opID := cdlDies(t, e, func(l awsapi.Lambda) awsapi.Lambda {
		return cdlLambda{Lambda: l, afterDelete: func(string) { panic(cdlDeath{"after DeleteFunction"}) }}
	}, h)
	_ = h
	before, mut := e.state(t), e.mutations()

	_, err := rcv.Rollback(t.Context(), e.cdlRollbackDeps(e.cdlGitHub()), e.cdlRollbackInput(false))

	var ie *rcv.IrreversibleError
	if !errors.Is(err, rcv.ErrRollbackIrreversible) || !errors.As(err, &ie) || !reflect.DeepEqual(ie.Functions, []string{e.names["old"]}) {
		t.Fatalf("rollback: %v, want the irreversible refusal naming the open delete", err)
	}
	e.requireNoWrite(t, mut, "a refused rollback")
	if after := e.state(t); after != before {
		t.Fatalf("STATE changed: %+v -> %+v", before, after)
	}
	if row := e.cdlDeleteRow(t, opID, "old"); row.Status != model.StepIntent {
		t.Fatalf("DELETE_FUNCTION = %s: a refused rollback must leave the ledger as it was", row.Status)
	}
}

// CH-10.1 and the lease (Rule 5): the process is paused right before the irreversible call (it reads
// the aliases of the function), its reservation expires and another process takes the service over.
// When the first one wakes up its guard refuses: DeleteFunction is NEVER sent by the process that
// no longer owns the service, the function is still there, and it did not write a block or a
// confirmation over the new owner.
func TestChaos_CH10_1_ProcessThatLostItsLeaseBeforeTheDeleteNeverSendsIt(t *testing.T) {
	e, h := cdlScenario(t, "old")
	var calls atomic.Int32
	deps := e.cdlDeps(func(l awsapi.Lambda) awsapi.Lambda { return cdlLambda{Lambda: l, calls: &calls} })
	g := &cdlGateAliases{arrived: make(chan struct{}), release: make(chan struct{})}
	deps.Clients.Aliases = g
	s, err := Run(t.Context(), deps, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	opID := s.r.opID

	done := make(chan error, 1)
	go func() { _, err := s.Execute(); done <- err }()
	cdlRecv(t, g.arrived, "the process to reach the delete")
	stealLease(t, e, s)
	close(g.release)
	err = <-done

	if !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("Execute: %v, want the lost lease", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the process without the lease sent DeleteFunction %d time(s)", n)
	}
	if !e.cdlExists(t, "old") {
		t.Fatal("the function was deleted by a process that lost its lease")
	}
	st := e.state(t)
	if st.LeaseOwner != "9999/1/thief" || st.LeaseEpoch != 2 || st.Availability != model.AvailabilityBusy || st.ActiveOperationID != opID {
		t.Fatalf("state = %+v: the new owner's reservation was changed", st)
	}
	if row := e.cdlDeleteRow(t, opID, "old"); row.Status == model.StepConfirmed || row.Status == model.StepFailed {
		t.Fatalf("DELETE_FUNCTION = %s: a process without the lease closed a row", row.Status)
	}
	if op := e.op(t, opID); op.Status == model.OpBlocked || op.Status == model.OpSucceeded {
		t.Fatalf("op = %+v: a process without the lease wrote the end of the operation", op)
	}
}

// cdlGateAliases stops the first ListAliases (the protection of the delete reads it right before
// the guard) until the test lets it go.
type cdlGateAliases struct {
	once             sync.Once
	arrived, release chan struct{}
}

func (g *cdlGateAliases) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, o ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	g.once.Do(func() {
		close(g.arrived)
		select {
		case <-g.release:
		case <-ctx.Done():
		}
	})
	return stubAliases{}.ListAliases(ctx, in, o...)
}

func cdlRecv(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func containsWarning(ws []string, sub string) bool {
	for _, w := range ws {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

// servedVersionOf is the version the live alias of a function serves in the fake Lambda.
func servedVersionOf(t *testing.T, e *env, key string) string {
	t.Helper()
	out, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names[key]), Name: aws.String("live")})
	if err != nil || out.FunctionVersion == nil {
		t.Fatalf("GetAlias %s: %v", key, err)
	}
	return *out.FunctionVersion
}

// CH-10.1 and the lease (Rule 5), the other delete path: the prune of old versions (X9) calls
// DeleteFunction outside the step engine, through guardedDeleter. A process that lost its lease
// right before the prune must not delete a single version. The reader the prune lists aliases
// with is the point where the process "is paused": it loses its reservation there, and no
// DeleteFunction reaches AWS afterwards (the wiring of the guard in prune(), not only the wrapper
// that TestGuardedDeleterRefusesWithoutAGuard covers).
func TestChaos_CH10_1_PruneOfAProcessThatLostItsLeaseNeverSendsDeleteFunction(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	e.extraVersions(t, "a", 5)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.KeepVersions = 2
	var calls atomic.Int32
	deps := e.cdlDeps(func(l awsapi.Lambda) awsapi.Lambda { return cdlLambda{Lambda: l, calls: &calls} })
	var s *Session
	deps.Clients.Aliases = &cdlStealOnPrune{e: e, t: t, session: &s, served: func() string { return e.aliasVersion(t, "a") }}
	s, err := Run(t.Context(), deps, in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	versions := e.versionsOf(t, "a")

	_, err = s.Execute()

	if st := deps.Clients.Aliases.(*cdlStealOnPrune); !st.stolen {
		t.Fatal("the lease was never stolen at the prune: the scenario proves nothing")
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the process without the lease sent DeleteFunction %d time(s) from the prune", n)
	}
	if got := e.versionsOf(t, "a"); !reflect.DeepEqual(got, append(slices.Clone(versions), "7")) {
		t.Fatalf("versions = %v, want %v plus the published 7: nothing was pruned", got, versions)
	}
	t.Logf("Execute ended with: %v", err)
}

// cdlStealOnPrune is the alias lister of a process that loses its lease the first time it is
// asked for the aliases AFTER the alias of "a" serves the new version (that is the prune: the steps
// that read aliases before it run while the alias still serves the old one).
type cdlStealOnPrune struct {
	e       *env
	t       *testing.T
	session **Session
	served  func() string
	stolen  bool
}

func (g *cdlStealOnPrune) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, o ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	if !g.stolen && g.served() == "7" {
		g.stolen = true
		stealLease(g.t, g.e, *g.session)
	}
	return stubAliases{}.ListAliases(ctx, in, o...)
}

// CH-10.1 + CH-05.2, a delete in UNKNOWN state is counted as irreversible. AWS applied the delete,
// the answer was lost and the verification could not read either: the step stays UNKNOWN and the
// service blocks AWS_RESULT_UNKNOWN. When the API is back, `rollback` resolves the step by
// reading AWS (the function is gone), so it refuses without --accept-irreversible and names the
// function and STATE does not change (resolving the step is the only write it makes).
func TestChaos_CH10_1_RollbackOfADeleteLeftUnknownCountsItAsIrreversible(t *testing.T) {
	e, h := cdlScenario(t, "old")
	d := e.cdlDeps(func(l awsapi.Lambda) awsapi.Lambda {
		return &clmGateway{shaLambda: l.(shaLambda), armOn: "DeleteFunction", afterArm: clmServerError(), readsOnly: true}
	})
	e.lam.LoseResponse("DeleteFunction", 1)

	rep, err := Deploy(t.Context(), d, e.execInput(h, "x1"))

	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockAWSResultUnknown {
		t.Fatalf("Deploy: %v (%+v), want BLOCKED AWS_RESULT_UNKNOWN", err, rep)
	}
	if row := e.cdlDeleteRow(t, rep.OperationID, "old"); row.Status != model.StepUnknown {
		t.Fatalf("setup: DELETE_FUNCTION is %s, want UNKNOWN", row.Status)
	}
	if e.cdlExists(t, "old") {
		t.Fatal("setup: AWS applied the delete, the function must be gone")
	}
	before := e.state(t)

	_, err = rcv.Rollback(t.Context(), e.cdlRollbackDeps(e.cdlGitHub()), e.cdlRollbackInput(false))

	var ie *rcv.IrreversibleError
	if !errors.Is(err, rcv.ErrRollbackIrreversible) || !errors.As(err, &ie) || !reflect.DeepEqual(ie.Functions, []string{e.names["old"]}) {
		t.Fatalf("rollback: %v, want the irreversible refusal naming the function whose delete was UNKNOWN", err)
	}
	if after := e.state(t); after != before {
		t.Fatalf("STATE changed: %+v -> %+v", before, after)
	}
}
