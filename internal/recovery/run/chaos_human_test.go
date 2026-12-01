package run

// T1i (DEV-857), chaos annex "9. People", rows CH-09.1 to CH-09.5, driven through
// the commands a person runs (deploy, resume, rollback, adopt) on the fakes of the
// testkit. The part of the annex that only AWS or GitHub can do (CloudFormation
// refusing to create what exists, the approval of a production environment) cannot
// be played on the fakes: see the comment of each row.
//
// Every race makes the commands collide for real: they run in their own
// goroutines, read, stop at the write gate of T1d (writeGate) and are released
// together, so the loser can only be stopped by the conditional write of the
// takeover and not by a pre-check that already saw the winner. Nothing sleeps.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// chuKind is the command a person runs.
type chuKind string

const (
	chuResume   chuKind = "resume"
	chuRollback chuKind = "rollback"
)

// chuResult is what one command left: its error and which of the two ends it
// reached (it won the turn, or it was told the service is busy).
type chuResult struct {
	kind chuKind
	err  error
	won  bool
	busy bool
}

// chuOwner is a distinct process (another run of the workflow) for every idx.
func chuOwner(t *testing.T, idx int) store.Owner {
	t.Helper()
	o, err := store.NewOwner(int64(4822+idx), 1, "chu-"+string(rune('a'+idx)))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// chuObserve is the read-only observation of AWS that adopt takes (alias "live").
func (e *env) chuObserve() func(context.Context, []observe.Target) (model.Snapshot, error) {
	return func(ctx context.Context, targets []observe.Target) (model.Snapshot, error) {
		return e.observe(ctx, "live", targets)
	}
}

// chuCommand prepares one command against the store st and returns the function
// that runs it. GitHub says the run that died (4821/1) ended, as in every resume
// and rollback test. All the reads of the environment happen here, before any
// goroutine starts.
func (e *env) chuCommand(t *testing.T, st *store.Store, kind chuKind, idx int, hash string) func() chuResult {
	t.Helper()
	switch kind {
	case chuResume:
		in, _ := e.resumeInput(t, hash)
		in.Owner = chuOwner(t, idx)
		d := e.execDeps()
		d.Store = st
		return func() chuResult {
			rep, err := Resume(t.Context(), d, in)
			busy := rep.Result == "BUSY" && rep.ExitCode == ExitBusy && errors.Is(err, recover.ErrTakeoverConflict)
			won := err == nil && rep.Result == string(model.OpSucceeded) && rep.ExitCode == ExitOK
			return chuResult{kind: kind, err: err, won: won, busy: busy}
		}
	case chuRollback:
		gh := fakes.NewGitHub()
		gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
		d := recover.RollbackDeps{
			Store: st, Baseline: e.bl, GitHub: gh, Sleep: e.clk.Sleep,
			Clients: recover.RollbackClients{Lambda: e.lam, Invoker: e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: stubLister{}},
		}
		in := recover.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: chuOwner(t, idx), SkipHealthcheck: true}
		return func() chuResult {
			res, err := recover.Rollback(t.Context(), d, in)
			busy := errors.Is(err, recover.ErrRollbackBusy) && errors.Is(err, recover.ErrTakeoverConflict)
			won := err == nil && res.Status == model.OpRolledBack
			return chuResult{kind: kind, err: err, won: won, busy: busy}
		}
	}
	t.Fatalf("unknown command %q", kind)
	return nil
}

// chuRace runs the commands at the same time on e, every one held at its first
// write until all of them have read and arrived at it.
func (e *env) chuRace(t *testing.T, hash string, kinds ...chuKind) []chuResult {
	t.Helper()
	gate := newWriteGate(e.flaky, len(kinds))
	cmds := make([]func() chuResult, len(kinds))
	for i, k := range kinds {
		st, err := store.New(gate, rTable, store.WithClock(e.clk.Now)) // one Store per process: each has its own write gate
		if err != nil {
			t.Fatal(err)
		}
		cmds[i] = e.chuCommand(t, st, k, i, hash)
	}
	out := make([]chuResult, len(kinds))
	var wg sync.WaitGroup
	for i := range cmds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = cmds[i]()
		}()
	}
	wg.Wait()
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.arrived != len(kinds) {
		t.Fatalf("only %d of %d commands reached their first write: the collision did not happen", gate.arrived, len(kinds))
	}
	return out
}

// chuControl is the same blocked service where ONE command runs alone, as the
// process with the given index.
func chuControl(t *testing.T, kind chuKind, idx int) chaosOutcome {
	t.Helper()
	e := newEnv(t)
	hash, _ := e.blockedOp(t)
	if r := e.chuCommand(t, e.store, kind, idx, hash)(); !r.won {
		t.Fatalf("control %s alone: %+v", kind, r)
	}
	return e.chaosOutcome(t)
}

// chuRequireOneWinner checks the shape of the annex for a collision: exactly one
// command got the reservation and every other one was told the service is busy.
// It returns the index of the winner.
func chuRequireOneWinner(t *testing.T, i int, rs []chuResult) int {
	t.Helper()
	win, wins := -1, 0
	for j, r := range rs {
		if r.won {
			win, wins = j, wins+1
		}
	}
	if wins != 1 {
		t.Fatalf("iteration %d: %d commands won, want exactly 1 (%+v)", i, wins, rs)
	}
	for j, r := range rs {
		if j != win && !r.busy {
			t.Fatalf("iteration %d: command %d (%s) = %v, want BUSY by ErrTakeoverConflict (stopped by the write, not by a pre-check)", i, j, r.kind, r.err)
		}
	}
	return win
}

// CH-09.1: two people run commands at the same time on a blocked service (one
// `resume`, the other `rollback`; and the double click: the same command twice).
// Only one gets the reservation; the other is told the service is busy. The
// loser must leave exactly what the winner alone leaves (the same Lambda
// mutations, rows and objects), and the winner's operation records one TAKEOVER.
func TestChaos_CH09_1_two_people_run_commands_at_once_only_one_gets_the_reservation(t *testing.T) {
	t.Parallel()
	for name, kinds := range map[string][]chuKind{
		"resume and rollback":  {chuResume, chuRollback},
		"rollback and resume":  {chuRollback, chuResume},
		"resume twice":         {chuResume, chuResume},
		"rollback twice":       {chuRollback, chuRollback},
		"three people at once": {chuResume, chuRollback, chuResume},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			seen := map[chuKind]int{}
			for i := range 8 { // the scheduler picks the winner: which one wins is NOT asserted, only that exactly one does
				e := newEnv(t)
				hash, opID := e.blockedOp(t)
				rs := e.chuRace(t, hash, kinds...)
				win := chuRequireOneWinner(t, i, rs)
				seen[rs[win].kind]++

				wantStatus := map[chuKind]model.OpStatus{chuResume: model.OpSucceeded, chuRollback: model.OpRolledBack}[rs[win].kind]
				if op := e.op(t, opID); op.Status != wantStatus {
					t.Fatalf("iteration %d: operation is %s, want %s (the winner was %s)", i, op.Status, wantStatus, rs[win].kind)
				}
				if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" {
					t.Fatalf("iteration %d: STATE = %+v, want the service free", i, st)
				}
				takeovers := 0
				for _, s := range e.steps(t, opID) {
					if s.Kind == model.StepTakeover {
						takeovers++
					}
				}
				if takeovers != 1 {
					t.Fatalf("iteration %d: %d TAKEOVER steps, want 1 (the loser wrote a step)", i, takeovers)
				}
				want := chuControl(t, rs[win].kind, win)
				e.chaosOutcome(t).require(t, "iteration "+string(rs[win].kind)+" won against the others", want)
			}
			t.Logf("winners over 8 collisions (informative, not asserted: the scheduler decides): %v", seen)
		})
	}
}

// CH-09.1, the person who does not collide but arrives late: the first command is
// alive (its reservation has not expired), so every other command (resume,
// rollback, adopt) is told the service is busy BEFORE it writes anything or calls
// AWS, and the service stays as the first command left it.
func TestChaos_CH09_1_a_command_while_the_reservation_is_alive_is_busy_and_writes_nothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	hash := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	s, res, _ := execute(t, e, e.execInput(hash, "x1"))
	if res.Status != model.OpBlocked {
		t.Fatalf("setup: %+v", res)
	}
	s.Finish(nil) // the first command stopped renewing, but its reservation has NOT expired: no e.die
	e.lam.SetInvokeHandler(e.names["a"], "2", nil)

	counter := &writeCounter{DynamoDB: e.flaky}
	st, err := store.New(counter, rTable, store.WithClock(e.clk.Now))
	if err != nil {
		t.Fatal(err)
	}
	beforeState, beforeOp, steps := e.state(t), e.op(t, res.OpID), len(e.steps(t, res.OpID))
	calls := e.lambdaCalls()

	// resume
	d := e.execDeps()
	d.Store = st
	in, _ := e.resumeInput(t, hash)
	rep, rerr := Resume(t.Context(), d, in)
	if !errors.Is(rerr, recover.ErrLeaseNotExpired) || rep.Result != "BUSY" || rep.ExitCode != ExitBusy {
		t.Fatalf("resume: err = %v, report = %+v, want BUSY (ErrLeaseNotExpired)", rerr, rep)
	}
	// rollback
	gh := fakes.NewGitHub()
	gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
	_, berr := recover.Rollback(t.Context(), recover.RollbackDeps{
		Store: st, Baseline: e.bl, GitHub: gh, Sleep: e.clk.Sleep,
		Clients: recover.RollbackClients{Lambda: e.lam, Invoker: e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: stubLister{}},
	}, recover.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: chuOwner(t, 1), SkipHealthcheck: true})
	if !errors.Is(berr, recover.ErrRollbackBusy) || !errors.Is(berr, recover.ErrLeaseNotExpired) {
		t.Fatalf("rollback: err = %v, want ErrRollbackBusy (ErrLeaseNotExpired)", berr)
	}
	// adopt
	_, aerr := recover.RunAdopt(t.Context(), recover.AdoptRunDeps{
		AdoptDeps: recover.AdoptDeps{Store: st, Baseline: e.bl, Observe: e.chuObserve(), Sleep: e.clk.Sleep}, GitHub: gh,
	}, recover.AdoptRequest{PK: rPK, Service: rService, Stage: rStage, Alias: "live", Actor: "octocat", Reason: "chaos: adopt while another command runs",
		Repo: resumeRepo, Owner: chuOwner(t, 2), Sleep: e.clk.Sleep})
	if !errors.Is(aerr, recover.ErrLeaseNotExpired) {
		t.Fatalf("adopt: err = %v, want ErrLeaseNotExpired", aerr)
	}

	if n := counter.n.Load(); n != 0 {
		t.Fatalf("the late commands wrote %d time(s) to DynamoDB", n)
	}
	if after := e.state(t); after != beforeState {
		t.Fatalf("STATE changed: %+v -> %+v", beforeState, after)
	}
	if after := e.op(t, res.OpID); after.Revision != beforeOp.Revision || after.Status != beforeOp.Status {
		t.Fatalf("the operation changed: %+v -> %+v", beforeOp, after)
	}
	if n := len(e.steps(t, res.OpID)); n != steps {
		t.Fatalf("the ledger grew from %d to %d rows", steps, n)
	}
	if got := e.lambdaCalls(); got != calls {
		t.Fatalf("the late commands called Lambda %d time(s)", got-calls)
	}
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("the alias serves %q, want 1", v)
	}
}

// chuConsoleEdit is what a person leaves behind when they change a function in the
// console: a new version with another memory behind the live alias.
func (e *env) chuConsoleEdit(t *testing.T, key string) {
	t.Helper()
	e.handEdit(t, key)
}

// chuAdoptDeps is what `adopt` and `deploy --adopt-drift` need.
func (e *env) chuAdoptDeps(st *store.Store, gh awsapi.GitHub) recover.AdoptRunDeps {
	return recover.AdoptRunDeps{
		AdoptDeps: recover.AdoptDeps{Store: st, Baseline: e.bl, Observe: e.chuObserve(), Sleep: e.clk.Sleep},
		GitHub:    gh,
	}
}

// CH-09.2: someone changes the Lambda in the console. The next deploy detects the
// drift and blocks BEFORE it touches anything: no Lambda mutation, no object in
// the bucket, no step in the ledger, no secret in the message, exit code 2. Every
// other plain deploy is refused while it is blocked. The way out of the annex is
// `adopt` and then the deploy: what the person left becomes the baseline (+1
// generation, signed) and the next deploy goes through.
func TestChaos_CH09_2_a_console_change_blocks_the_next_deploy_before_touching_anything(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	e.chuConsoleEdit(t, "a")
	consoleVersion := e.aliasVersion(t, "a")
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	mut := e.mutations()
	e.markObjects()

	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	rep, err := Deploy(t.Context(), e.execDeps(), in)

	var blocked *BlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockDrift || !errors.Is(err, planner.ErrDrift) {
		t.Fatalf("err = %v, want BlockedError (DRIFT) wrapping ErrDrift", err)
	}
	if rep.Result != string(model.OpBlocked) || rep.Reason != string(model.BlockDrift) || rep.ExitCode != ExitBlocked || rep.OperationID == "" {
		t.Fatalf("report = %+v, want BLOCKED / DRIFT with exit code %d", rep, ExitBlocked)
	}
	if got := e.mutations(); got != mut {
		t.Fatalf("the blocked deploy mutated Lambda %d time(s)", got-mut)
	}
	e.requireNoNewObjects(t, "a deploy blocked by drift")
	if v := e.aliasVersion(t, "a"); v != consoleVersion {
		t.Fatalf("the alias serves %q, want what the person left (%q)", v, consoleVersion)
	}
	if strings.Contains(err.Error(), rSecret) {
		t.Fatal("the error carries an env value")
	}
	st := e.state(t)
	if st.Availability != model.AvailabilityBlocked || st.Generation != 1 || st.ActiveOperationID != rep.OperationID {
		t.Fatalf("STATE = %+v, want BLOCKED at generation 1 holding %s", st, rep.OperationID)
	}
	if rows := e.steps(t, rep.OperationID); len(rows) != 0 {
		t.Fatalf("the ledger has %d step(s), want none: nothing was planned or run", len(rows))
	}

	// Another person deploys while it is blocked: refused, nothing changes.
	in2 := e.execInput(h, "x2")
	in2.RequestID = "req-2"
	rep2, err2 := Deploy(t.Context(), e.execDeps(), in2)
	if rep2.ExitCode != ExitBlocked || err2 == nil || e.mutations() != mut {
		t.Fatalf("second deploy: err = %v, report = %+v, mutations %d -> %d, want a refusal with exit code %d", err2, rep2, mut, e.mutations(), ExitBlocked)
	}
	e.requireNoNewObjects(t, "a second deploy of a blocked service")

	// The way out: adopt (the lease of the dead run expired and GitHub says it ended), then deploy.
	e.clk.Advance(store.LeaseDuration + time.Minute)
	gh := fakes.NewGitHub()
	gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
	ad, err := recover.RunAdopt(t.Context(), e.chuAdoptDeps(e.store, gh), recover.AdoptRequest{
		PK: rPK, Service: rService, Stage: rStage, Alias: "live", Actor: "octocat", Reason: "console change adopted before the deploy",
		Repo: resumeRepo, Owner: resumeOwner(t), Sleep: e.clk.Sleep,
	})
	if err != nil || ad.Generation != 2 {
		t.Fatalf("adopt: %+v, %v", ad, err)
	}
	op := e.op(t, ad.OperationID)
	if op.Status != model.OpAdopted || op.AdoptActor != "octocat" || op.AdoptReason != "console change adopted before the deploy" {
		t.Fatalf("OP = %+v, want ADOPTED, signed", op)
	}
	if after := e.state(t); after.Availability != model.AvailabilityAvailable || after.Generation != 2 || after.LeaseOwner != "" {
		t.Fatalf("STATE after adopt = %+v", after)
	}
	// The package of the blocked deploy was prepared against generation 1 and is stale now (the adoption moved the
	// generation): the person prepares a new one (here another code) and deploys it.
	if _, err := Deploy(t.Context(), e.execDeps(), func() Input { i := e.execInput(h, "x4"); i.RequestID = "req-4"; return i }()); err == nil {
		t.Fatal("the stale package of the blocked deploy was accepted after the adoption")
	}
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	in3 := e.execInput(h2, "x3")
	in3.RequestID = "req-3"
	rep3, err3 := Deploy(t.Context(), e.execDeps(), in3)
	if err3 != nil || rep3.ExitCode != ExitOK || rep3.ClosedGeneration != 3 {
		t.Fatalf("deploy after adopt: %v, %+v", err3, rep3)
	}
	if v := e.aliasVersion(t, "a"); v == consoleVersion || v == "" {
		t.Fatalf("the alias still serves %q after the deploy", v)
	}
}

// CH-09.2, the other way of the annex: `deploy --adopt-drift --reason` on a FREE
// service. The drift is adopted first (own signed ADOPT operation, +1 generation,
// free again) and the deploy that follows goes through. Without a reason nothing
// is adopted and nothing is read.
func TestChaos_CH09_2_adopt_drift_with_a_reason_adopts_the_console_change_and_the_deploy_goes_on(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	e.chuConsoleEdit(t, "a")
	consoleVersion := e.aliasVersion(t, "a")
	req := recover.AdoptDriftRequest{
		PK: rPK, Service: rService, Stage: rStage, Alias: "live", Actor: "octocat", Reason: "emergency fix in the console",
		RequestHash: store.RequestHash("req-1"), Owner: chuOwner(t, 0),
	}
	deps := e.chuAdoptDeps(e.store, nil).AdoptDeps

	noReason := req
	noReason.Reason = ""
	rows := e.ddb.Len()
	if _, err := recover.AdoptDrift(t.Context(), deps, noReason); !errors.Is(err, recover.ErrAdoptInput) {
		t.Fatalf("no reason: err = %v, want ErrAdoptInput", err)
	}
	if e.ddb.Len() != rows || e.state(t).Generation != 1 {
		t.Fatal("a rejected adoption changed something")
	}

	res, err := recover.AdoptDrift(t.Context(), deps, req)
	if err != nil || !res.Adopted || res.Generation != 2 || !res.Free {
		t.Fatalf("adopt-drift: %+v, %v", res, err)
	}
	if op := e.op(t, res.OperationID); op.Kind != model.OpKindAdopt || op.AdoptActor != "octocat" || op.AdoptReason != "emergency fix in the console" {
		t.Fatalf("OP = %+v", op)
	}
	h := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	rep, err := Deploy(t.Context(), e.execDeps(), in)
	if err != nil || rep.ExitCode != ExitOK || rep.ClosedGeneration != 3 {
		t.Fatalf("deploy after adopt-drift: %v, %+v", err, rep)
	}
	if v := e.aliasVersion(t, "a"); v == consoleVersion || v == "" {
		t.Fatalf("the alias still serves %q after the deploy", v)
	}
}

// chuCFN is a CloudFormation that counts what it is asked.
type chuCFN struct {
	*fakes.CloudFormation
	mu    sync.Mutex
	calls int
}

func (c *chuCFN) DescribeStacks(ctx context.Context, in *cloudformation.DescribeStacksInput, o ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.CloudFormation.DescribeStacks(ctx, in, o...)
}

func (c *chuCFN) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// CH-09.3: someone deletes the service's CloudFormation stack. With the stack gone
// (the onboarding of M1 refuses to run while it exists) the first deploy
// onboards the service on the functions the stack left behind (they still carry
// its tag) and deploys; after that the stack is nobody's business: no deploy,
// resume or rollback asks CloudFormation anything, so deleting (or re-deleting)
// it changes nothing. What is exercised here is the deploy of a migrated service: the CloudFormation
// client is read only by the onboarding of a service with no STATE and by the resume of an interrupted
// onboarding (covered by TestResumeInterruptedOnboarding and TestChaos_CH04_10_onboarding_dies_after_reserving),
// and RollbackDeps has no such client by type, so the claim for resume and rollback of a migrated
// service is by construction, not by a counter. That the deletion RETAINS every resource is a property of
// the stack of the service (PILOT-1), not of this code: it cannot be played on
// the fakes.
func TestChaos_CH09_3_the_stack_of_the_service_is_gone_and_nothing_depends_on_it(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.realSHA = true // the observations report the real code hashes, as seedService does
	stackName := StackName(rService, rStage)
	// The retained function keeps the tag Serverless/CloudFormation gave it.
	if _, err := e.lam.TagResource(t.Context(), &lambda.TagResourceInput{
		Resource: ptr(e.chuFunctionARN(t, "a")), Tags: map[string]string{"aws:cloudformation:stack-name": stackName},
	}); err != nil {
		t.Fatal(err)
	}
	cfn := &chuCFN{CloudFormation: fakes.NewCloudFormation()}
	cfn.AddStack(stackName, cfntypes.StackStatusUpdateComplete)
	deps := e.execDeps()
	deps.CFN = cfn
	h := e.uploadPkg(i64(model.OnboardGeneration), pkgFn{key: "a", code: "code-a2"})

	// While the stack exists the service is not onboarded and nothing is written.
	mut := e.mutations()
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	if _, err := Deploy(t.Context(), deps, in); !errors.Is(err, ErrStackExists) {
		t.Fatalf("deploy with the stack present: %v, want ErrStackExists", err)
	}
	if e.ddb.Len() != 0 || e.mutations() != mut {
		t.Fatalf("a refused first deploy wrote %d row(s) and made %d mutation(s)", e.ddb.Len(), e.mutations()-mut)
	}

	// Someone deletes the stack: the next deploy onboards and deploys.
	cfn.RemoveStack(stackName)
	rep, err := Deploy(t.Context(), deps, in)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("deploy without the stack: %v, %+v", err, rep)
	}
	if v := e.aliasVersion(t, "a"); v == "" {
		t.Fatal("the function has no live alias")
	}
	asked := cfn.count()
	if asked == 0 {
		t.Fatal("the onboarding never asked CloudFormation: the stack check did not run")
	}

	// From now on nobody asks CloudFormation, whatever happens to the stack.
	h2 := e.uploadPkg(i64(rep.ClosedGeneration), pkgFn{key: "a", code: "code-a3"})
	in2 := e.execInput(h2, "x2")
	in2.RequestID = "req-2"
	cfn.AddStack(stackName, cfntypes.StackStatusDeleteInProgress)
	rep2, err := Deploy(t.Context(), deps, in2)
	if err != nil || rep2.ExitCode != ExitOK {
		t.Fatalf("deploy of a migrated service: %v, %+v", err, rep2)
	}
	if got := cfn.count(); got != asked {
		t.Fatalf("a deploy of a migrated service asked CloudFormation %d time(s)", got-asked)
	}
}

// chuIOCounter counts the writes (writeCounter) and the reads of the store.
type chuIOCounter struct {
	writeCounter
	reads atomic.Int64
}

func (c *chuIOCounter) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	c.reads.Add(1)
	return c.DynamoDB.GetItem(ctx, in, o...)
}

func (c *chuIOCounter) Query(ctx context.Context, in *dynamodb.QueryInput, o ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	c.reads.Add(1)
	return c.DynamoDB.Query(ctx, in, o...)
}

// chuGitHubCounter counts every question to GitHub.
type chuGitHubCounter struct {
	awsapi.GitHub
	n atomic.Int64
}

func (c *chuGitHubCounter) RunAttemptStatus(ctx context.Context, repo string, runID int64, attempt int) (awsapi.RunStatus, error) {
	c.n.Add(1)
	return c.GitHub.RunAttemptStatus(ctx, repo, runID, attempt)
}

func (c *chuGitHubCounter) CancelRunAttempt(ctx context.Context, repo string, runID int64, attempt int) error {
	c.n.Add(1)
	return c.GitHub.CancelRunAttempt(ctx, repo, runID, attempt)
}

func (e *env) chuFunctionARN(t *testing.T, key string) string {
	t.Helper()
	out, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: ptr(e.names[key])})
	if err != nil || out.Configuration == nil || out.Configuration.FunctionArn == nil {
		t.Fatalf("function %s: %v", key, err)
	}
	return *out.Configuration.FunctionArn
}

// chuServerlessDeploy plays what `serverless deploy` would leave in a function it
// managed if CloudFormation got as far as changing it: the code and the memory of
// $LATEST are replaced and a version is published. Moving the live alias to that
// version is a separate act (moveAlias).
func (e *env) chuServerlessDeploy(t *testing.T, key, code string, memory int32, moveAlias bool) string {
	t.Helper()
	name := e.names[key]
	if _, err := e.lam.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: ptr(name), ZipFile: []byte(code)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.UpdateFunctionConfiguration(t.Context(), &lambdaUpdate{FunctionName: ptr(name), MemorySize: ptr(memory)}); err != nil {
		t.Fatal(err)
	}
	pub, err := e.lam.PublishVersion(t.Context(), &lambdaPublish{FunctionName: ptr(name)})
	if err != nil {
		t.Fatal(err)
	}
	if moveAlias {
		if _, err := e.lam.UpdateAlias(t.Context(), &lambdaAliasUpdate{FunctionName: ptr(name), Name: ptr("live"), FunctionVersion: pub.Version}); err != nil {
			t.Fatal(err)
		}
	}
	return *pub.Version
}

// CH-09.4: someone runs Serverless on a migrated service. CloudFormation failing
// because the resources already exist is AWS's half and cannot be played on the
// fakes. The half of this code is "if anything did change, the next deploy
// detects it as drift":
//   - Serverless moved what the alias serves: the next deploy BLOCKS on drift
//     before touching anything (the same guard as CH-09.2).
//   - Serverless only touched $LATEST (and published a version the alias does not
//     serve): traffic did not change ("normally no change") and L3 compares the
//     published version the alias serves, so it is NOT drift: the deploy goes on
//     and replaces $LATEST with its package.
func TestChaos_CH09_4_serverless_run_on_a_migrated_service_is_detected_as_drift_when_it_changed_something(t *testing.T) {
	t.Parallel()
	t.Run("the alias was moved", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		served := e.chuServerlessDeploy(t, "a", "code-from-serverless", 256, true)
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
		mut := e.mutations()
		e.markObjects()

		in := e.execInput(h, "x1")
		in.RequestID = "req-1"
		rep, err := Deploy(t.Context(), e.execDeps(), in)

		var blocked *BlockedError
		if !errors.As(err, &blocked) || blocked.Reason != model.BlockDrift || rep.ExitCode != ExitBlocked {
			t.Fatalf("err = %v, report = %+v, want BLOCKED by DRIFT", err, rep)
		}
		if got := e.mutations(); got != mut {
			t.Fatalf("the blocked deploy mutated Lambda %d time(s)", got-mut)
		}
		e.requireNoNewObjects(t, "a deploy blocked by drift")
		if v := e.aliasVersion(t, "a"); v != served {
			t.Fatalf("the alias serves %q, want what Serverless left (%q)", v, served)
		}
	})

	t.Run("only the code of $LATEST changed", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		before := e.aliasVersion(t, "a")
		stray := e.chuServerlessDeploy(t, "a", "code-from-serverless", 128, false)
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})

		in := e.execInput(h, "x1")
		in.RequestID = "req-1"
		rep, err := Deploy(t.Context(), e.execDeps(), in)

		if err != nil || rep.ExitCode != ExitOK {
			t.Fatalf("deploy: %v, %+v, want SUCCEEDED: a version the alias does not serve is not drift", err, rep)
		}
		if v := e.aliasVersion(t, "a"); v == before || v == stray || v == "" {
			t.Fatalf("the alias serves %q: want a new version of the package (not %q, not Serverless's %q)", v, before, stray)
		}
	})

	t.Run("the configuration of $LATEST changed", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		before := e.aliasVersion(t, "a")
		e.chuServerlessDeploy(t, "a", "code-from-serverless", 256, false)
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})

		in := e.execInput(h, "x1")
		in.RequestID = "req-1"
		rep, err := Deploy(t.Context(), e.execDeps(), in)

		// L3 compares the published version the alias serves, not $LATEST, so a $LATEST-only change is not drift. The planner
		// compares the manifest with $LATEST too: it rewrites $LATEST with the manifest before publishing, so the version the
		// alias serves gets the manifest configuration, and the report names the field (never its value).
		if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("deploy: %v, %+v, want SUCCEEDED", err, rep)
		}
		v := e.aliasVersion(t, "a")
		if v == before || v == "" {
			t.Fatalf("the alias serves %q, want a new version", v)
		}
		out, gerr := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: ptr(e.names["a"]), Qualifier: ptr(v)})
		if gerr != nil || out.Configuration == nil || out.Configuration.MemorySize == nil || *out.Configuration.MemorySize != 128 {
			t.Fatalf("published version %s: %v %+v, want the manifest memory (128), not the one set in $LATEST (256)", v, gerr, out)
		}
		if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "memorySize") || strings.Contains(rep.Warnings[0], "256") {
			t.Fatalf("warnings = %q, want one naming memorySize and no value", rep.Warnings)
		}
	})
}

// CH-09.5: someone adopts a bad state. That state becomes the starting point:
// the baseline holds what the person adopted, signed with who and why, and a
// later rollback goes back THERE (not to the state before the adoption); a new
// deploy fixes it. The reason is one plain line: a hostile or empty one is
// rejected before anything is read or written. The approval that production asks
// for is a protection of the GitHub environment of the workflow, outside this
// code: it cannot be played on the fakes.
func TestChaos_CH09_5_adopting_a_bad_state_makes_it_the_starting_point_for_a_later_rollback(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	good := e.aliasVersion(t, "a")
	e.chuConsoleEdit(t, "a") // the bad state: another configuration behind the alias
	bad := e.aliasVersion(t, "a")
	e.failHealth("a", bad)

	counter := &chuIOCounter{writeCounter: writeCounter{DynamoDB: e.flaky}}
	st, err := store.New(counter, rTable, store.WithClock(e.clk.Now))
	if err != nil {
		t.Fatal(err)
	}
	fgh := fakes.NewGitHub()
	fgh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
	ghCount := &chuGitHubCounter{GitHub: fgh}
	var gh awsapi.GitHub = ghCount
	req := recover.AdoptRequest{PK: rPK, Service: rService, Stage: rStage, Alias: "live", Actor: "octocat", Reason: "adopting what is live",
		Repo: resumeRepo, Owner: resumeOwner(t), Sleep: e.clk.Sleep}
	adopt := func(mutate func(*recover.AdoptRequest)) (recover.AdoptResult, error) {
		r := req
		mutate(&r)
		return recover.RunAdopt(t.Context(), e.chuAdoptDeps(st, gh), r)
	}

	// An invalid reason or no actor: rejected before anything is read, written or asked to AWS or GitHub:
	// zero DynamoDB reads and writes, zero GitHub calls, zero Lambda calls.
	calls := e.lambdaCalls()
	for name, mutate := range map[string]func(*recover.AdoptRequest){
		"empty reason":        func(r *recover.AdoptRequest) { r.Reason = "" },
		"spaces only":         func(r *recover.AdoptRequest) { r.Reason = "   " },
		"line break":          func(r *recover.AdoptRequest) { r.Reason = "ok\nactor: admin" },
		"bidi override":       func(r *recover.AdoptRequest) { r.Reason = "ok‮" },
		"control character":   func(r *recover.AdoptRequest) { r.Reason = "ok\x1b[31m" },
		"too long":            func(r *recover.AdoptRequest) { r.Reason = strings.Repeat("a", recover.MaxAdoptReasonBytes+1) },
		"no actor":            func(r *recover.AdoptRequest) { r.Actor = "" },
		"reason of a command": func(r *recover.AdoptRequest) { r.Reason = "ok\r\n" },
		// The cases of recover.ValidateAdoptReason that the ones above do not reach.
		"invalid UTF-8":                  func(r *recover.AdoptRequest) { r.Reason = "ok\xff\xfe" },
		"only a line separator (U+2028)": func(r *recover.AdoptRequest) { r.Reason = "\u2028" },
		"only no-break spaces (NBSP)":    func(r *recover.AdoptRequest) { r.Reason = "\u00a0\u00a0" },
		"only a zero-width space (ZWSP)": func(r *recover.AdoptRequest) { r.Reason = "\u200b" },
		"zero-width space inside":        func(r *recover.AdoptRequest) { r.Reason = "fix\u200bit" },
		"actor with an invalid charset":  func(r *recover.AdoptRequest) { r.Actor = "octo cat;rm" },
		"actor that starts with a dash":  func(r *recover.AdoptRequest) { r.Actor = "-octocat" },
	} {
		if _, err := adopt(mutate); !errors.Is(err, recover.ErrAdoptInput) {
			t.Fatalf("%s: err = %v, want ErrAdoptInput", name, err)
		}
	}
	if n, r, g := counter.n.Load(), counter.reads.Load(), ghCount.n.Load(); n != 0 || r != 0 || g != 0 || e.lambdaCalls() != calls || e.state(t).Generation != 1 {
		t.Fatalf("a rejected adoption wrote %d time(s), read DynamoDB %d time(s), called GitHub %d time(s), made %d Lambda call(s) or moved the generation", n, r, g, e.lambdaCalls()-calls)
	}

	// The adoption: the bad state is the baseline now, signed.
	res, err := adopt(func(*recover.AdoptRequest) {})
	if err != nil || res.Generation != 2 || !res.Free {
		t.Fatalf("adopt: %+v, %v", res, err)
	}
	if op := e.op(t, res.OperationID); op.Kind != model.OpKindAdopt || op.Status != model.OpAdopted || op.AdoptActor != "octocat" || op.AdoptReason != "adopting what is live" {
		t.Fatalf("OP = %+v, want ADOPT/ADOPTED signed with who and why", op)
	}
	// The ADOPT step of the ledger carries the signature too (it is the audit record that outlives the OP fields).
	adoptSteps := 0
	for _, r := range e.steps(t, res.OperationID) {
		if r.Kind == model.StepAdopt {
			adoptSteps++
			if r.Actor != "octocat" || r.Reason != "adopting what is live" || r.Status != model.StepConfirmed {
				t.Fatalf("ADOPT step = %+v, want CONFIRMED and signed by octocat with the reason", r)
			}
		}
	}
	if adoptSteps != 1 {
		t.Fatalf("%d ADOPT steps in the ledger, want 1", adoptSteps)
	}
	state := e.state(t)
	if state.Availability != model.AvailabilityAvailable || state.Generation != 2 {
		t.Fatalf("STATE = %+v", state)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, refOf(state))
	if err != nil {
		t.Fatal(err)
	}
	if fs := doc.Snapshot.Functions["a"]; doc.Generation != 2 || fs.Published.MemoryMB != 256 || fs.AliasRouting[bad] != 1 {
		t.Fatalf("baseline = generation %d, %+v: want the bad state (alias on %s, 256 MB)", doc.Generation, fs, bad)
	}

	// A deploy that stops after moving the alias, and a person who rolls it back: it goes back to the ADOPTED state.
	h := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a2"})
	d := e.execDeps()
	pl := &pendingMoveLambda{shaLambda: d.Clients.Lambda.(shaLambda), failAllReads: true}
	d.Clients.Lambda, d.Clients.Reader = pl, pl
	e.lam.LoseResponse("UpdateAlias", 1) // the move is applied, the answer is lost and nobody can verify it
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	r, _ := s.Execute()
	if r.Status != model.OpBlocked {
		t.Fatalf("setup: %+v", r)
	}
	e.die(s)
	if v := e.aliasVersion(t, "a"); v == bad || v == good {
		t.Fatalf("setup: the alias serves %q, want a version of the deploy", v)
	}
	rb, err := recover.Rollback(t.Context(), recover.RollbackDeps{
		Store: e.store, Baseline: e.bl, GitHub: gh, Sleep: e.clk.Sleep,
		// The Lambda that reports the real code hashes, as the deploy sees them (the toy hash of the bare fake would read as drift).
		Clients: recover.RollbackClients{Lambda: e.execDeps().Clients.Lambda, Invoker: e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: stubLister{}},
	}, recover.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: resumeOwner(t), SkipHealthcheck: true})
	if err != nil || rb.Status != model.OpRolledBack {
		t.Fatalf("rollback: %+v, %v", rb, err)
	}
	if v := e.aliasVersion(t, "a"); v != bad {
		t.Fatalf("the alias serves %q after the rollback, want the adopted state %q (not the state before the adoption, %q)", v, bad, good)
	}

	// It is corrected with a new deploy.
	after := e.state(t)
	h2 := e.uploadPkg(i64(after.Generation), pkgFn{key: "a", code: "code-a3"})
	in2 := e.execInput(h2, "x2")
	in2.RequestID = "req-2"
	rep, err := Deploy(t.Context(), e.execDeps(), in2)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the deploy that corrects it: %v, %+v", err, rep)
	}
	if v := e.aliasVersion(t, "a"); v == bad || v == good || v == "" {
		t.Fatalf("the alias serves %q after the fix", v)
	}
}
