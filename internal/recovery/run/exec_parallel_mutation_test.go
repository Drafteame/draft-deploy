package run

// Tests that pin rules of the parallel executor and its failure policy that no other test pinned: the size of the pool,
// the spaced final pings, a panic of a worker, the reason of a close with an open lane row, and the pure routing
// functions of the close table (stepNotApplied, definiteRejection, aliasMayHaveMoved, blockReasonOf, failedStep).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// The pool never runs more workers than Input.Concurrency: with 3 workers and 8 functions all parked inside their code
// update, exactly 3 calls are in flight, and a fourth worker (a pool one too big) would be in the call within the wait.
func TestParallelPoolNeverRunsMoreWorkersThanConcurrency(t *testing.T) {
	_, in, pl, d := parService(t, 8, 3)
	release := make(chan struct{})
	pl.hook = func(method, _ string) error {
		if method == "UpdateFunctionCode" {
			<-release
		}
		return nil
	}
	done := make(chan struct{})
	var rep Report
	var err error
	go func() { defer close(done); rep, err = Deploy(t.Context(), d, in) }()
	for deadline := time.Now().Add(10 * time.Second); pl.inFlight.Load() < 3 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // a worker beyond the pool, if the pool let it, is in the call by now
	peak := pl.peak.Load()
	close(release)
	<-done
	if peak != 3 {
		t.Fatalf("%d calls in flight with all workers parked, want exactly the pool size 3", peak)
	}
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
}

// A final ping of the direct flow that fails, after every alias moved, fails the service: every alias is put back and the
// operation ends ROLLED_BACK. The ping fails once, at the first of the spaced rounds; nothing after it would notice.
func TestParallelFailedSettlePingRestoresEveryAlias(t *testing.T) {
	e, in, pl, d := parService(t, 3, 3)
	var moved atomic.Int32
	var failed atomic.Bool
	pl.hook = func(method, _ string) error {
		if method == "UpdateAlias" {
			moved.Add(1)
		}
		return nil
	}
	e.lam.SetInvokeHandler(e.names["f01"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		if moved.Load() >= 3 && failed.CompareAndSwap(false, true) {
			return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"boom"}`)}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	rep, err := Deploy(t.Context(), d, in)
	if !failed.Load() {
		t.Fatal("the settle ping was never reached")
	}
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v, want ROLLED_BACK", err, rep)
	}
	e.requireAliasesOn(t, 3, "1")
	requireQuiet(t, e.steps(t, rep.OperationID))
}

// A panic of a worker is a bug, not a lane failure: it stops the run like any failure (nothing new starts, the call in
// flight finishes) and the operation BLOCKS at the lane row the panic left open.
func TestParallelWorkerPanicStopsTheRunAndBlocksAtTheOpenRow(t *testing.T) {
	e, in, pl, d := parService(t, 4, 2)
	a, b := e.names["f00"], e.names["f01"]
	panicked := make(chan struct{})
	pl.hook = func(method, fn string) error {
		switch {
		case method == "UpdateFunctionCode" && fn == a:
			defer close(panicked)
			panic("a bug in a worker")
		case method == "UpdateFunctionCode" && fn == b:
			<-panicked
			time.Sleep(100 * time.Millisecond) // the stop is set right after the panic is recovered
		}
		return nil
	}
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpBlocked) || rep.Reason != string(model.BlockAWSResultUnknown) {
		t.Fatalf("Deploy: %v %+v, want BLOCKED AWS_RESULT_UNKNOWN", err, rep)
	}
	e.requireAliasesOn(t, 4, "1")
	var open []model.Step
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Function == e.names["f02"] || r.Function == e.names["f03"] {
			t.Fatalf("a step of %s started after the panic: %+v", r.Function, r)
		}
		if !r.Status.IsClosed() {
			open = append(open, r)
		}
	}
	op, gerr := e.store.GetOp(t.Context(), rPK, rep.OperationID)
	if gerr != nil || len(open) != 1 || open[0].Function != a || op.BlockedStep != stepSeq(open[0]) {
		t.Fatalf("open rows = %+v, blocked step %d (%v), want the one of %s", open, op.BlockedStep, gerr, a)
	}
}

// A lane row left UNKNOWN (the answer was lost and the verification cannot read) closes the operation BLOCKED
// AWS_RESULT_UNKNOWN at the lowest open step, after the workers stopped and with nothing moved.
func TestParallelOpenLaneRowBlocksAWSResultUnknown(t *testing.T) {
	e, in, pl, d := parService(t, 3, 3)
	gw := &clmGateway{shaLambda: pl.shaLambda, armOn: "PublishVersion", afterArm: clmServerError(), readsOnly: true}
	d.Clients.Lambda, d.Clients.Reader = gw, gw
	e.lam.LoseResponse("PublishVersion", 1)
	aliasBefore := e.lam.CallCount("UpdateAlias")
	rep, err := Deploy(t.Context(), d, in)
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockAWSResultUnknown || rep.Result != string(model.OpBlocked) {
		t.Fatalf("Deploy: %v %+v, want BLOCKED AWS_RESULT_UNKNOWN", err, rep)
	}
	var open []model.Step
	for _, r := range e.steps(t, rep.OperationID) {
		if !r.Status.IsClosed() {
			open = append(open, r)
		}
	}
	op, gerr := e.store.GetOp(t.Context(), rPK, rep.OperationID)
	if gerr != nil || len(open) == 0 || op.BlockedStep != lowestSeq(open) {
		t.Fatalf("open rows = %+v, blocked step %d (%v), want the lowest open one", open, op.BlockedStep, gerr)
	}
	if n := e.lam.CallCount("UpdateAlias") - aliasBefore; n != 0 {
		t.Fatalf("UpdateAlias was called %d times: nothing may move with a lane open", n)
	}
	e.requireAliasesOn(t, 3, "1")
}

// A global step that fails in the pool (ENSURE_IAM before the functions, RECONCILE_HTTP_API after them) leaves its cause
// in its own ledger row, as it does one step at a time, so that `status` can say why.
func TestParallelGlobalStepFailureRecordsItsCauseInItsRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind model.StepKind
		op   string
		n    int
	}{
		{"ENSURE_IAM", model.StepEnsureIAM, "PutPolicy", 1},
		{"RECONCILE_HTTP_API", model.StepReconcileHTTPAPI, "PromoteStage", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChiSvc(t, chiNoEvents)
			c.w.refuse(tc.op, tc.n, chiDenied(tc.op))
			in := c.input("x1")
			in.Concurrency = 3
			sess, err := Run(t.Context(), c.deps(), in)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			t.Cleanup(func() { sess.Finish(nil) })
			res, xerr := sess.Execute()
			if xerr == nil {
				t.Fatalf("the deploy ended well: %+v", res)
			}
			var failed []model.Step
			for _, r := range c.e.steps(t, res.OpID) {
				if r.Status == model.StepFailed {
					failed = append(failed, r)
				}
			}
			if len(failed) != 1 || failed[0].Kind != tc.kind {
				t.Fatalf("FAILED steps = %+v, want only %s (%v)", failed, tc.kind, xerr)
			}
			if failed[0].FailureCause == "" {
				t.Fatalf("the FAILED %s row has no failure cause", tc.kind)
			}
		})
	}
}

// Which rows may have moved an alias: any step left INTENT or UNKNOWN, and a CONFIRMED UPDATE_ALIAS; nothing else.
func TestAliasMayHaveMovedByLedgerRow(t *testing.T) {
	for name, tc := range map[string]struct {
		row  model.Step
		want bool
	}{
		"INTENT step":             {model.Step{Kind: model.StepPublishVersion, Status: model.StepIntent}, true},
		"UNKNOWN step":            {model.Step{Kind: model.StepPublishVersion, Status: model.StepUnknown}, true},
		"INTENT alias":            {model.Step{Kind: model.StepUpdateAlias, Status: model.StepIntent}, true},
		"CONFIRMED alias":         {model.Step{Kind: model.StepUpdateAlias, Status: model.StepConfirmed}, true},
		"CONFIRMED other":         {model.Step{Kind: model.StepPublishVersion, Status: model.StepConfirmed}, false},
		"FAILED alias (rejected)": {model.Step{Kind: model.StepUpdateAlias, Status: model.StepFailed}, false},
		"FAILED other":            {model.Step{Kind: model.StepUpdateCode, Status: model.StepFailed}, false},
		"CONFIRMED stage":         {model.Step{Kind: model.StepValidateStage, Status: model.StepConfirmed}, false},
	} {
		if got := aliasMayHaveMoved(tc.row); got != tc.want {
			t.Errorf("%s: aliasMayHaveMoved = %v, want %v", name, got, tc.want)
		}
	}
}

func throttleErr() error {
	return &smithy.GenericAPIError{Code: "TooManyRequestsException", Message: "slow down", Fault: smithy.FaultClient}
}

// stepNotApplied: the row the failure is judged by decides. A step left INTENT or UNKNOWN is not known (it blocks); a FAILED
// multi-call step (ENSURE_IAM, RECONCILE_HTTP_API, SYNC_TRIGGERS) is a partial state whatever the error says when the error is a
// throttle that ran out, and also without a verify; every other FAILED step is a rejection of its call.
func TestStepNotAppliedByFailedRow(t *testing.T) {
	step := func(err error) error { return &engine.StepFailedError{Seq: 4, Err: err} }
	for name, tc := range map[string]struct {
		row  *model.Step
		err  error
		want bool
	}{
		"no row":                                           {nil, errors.New("x"), true},
		"CONFIRMED row":                                    {&model.Step{Kind: model.StepUpdateAlias, Status: model.StepConfirmed}, errors.New("x"), true},
		"INTENT row":                                       {&model.Step{Kind: model.StepUpdateCode, Status: model.StepIntent}, errors.New("x"), false},
		"UNKNOWN row":                                      {&model.Step{Kind: model.StepUpdateCode, Status: model.StepUnknown}, errors.New("x"), false},
		"FAILED single call":                               {&model.Step{Kind: model.StepUpdateCode, Status: model.StepFailed}, step(deniedErr("UpdateFunctionCode")), true},
		"FAILED verified not applied":                      {&model.Step{Kind: model.StepSyncTriggers, Status: model.StepFailed}, step(engine.ErrNotApplied), true},
		"FAILED ENSURE_IAM, throttled":                     {&model.Step{Kind: model.StepEnsureIAM, Status: model.StepFailed}, step(throttleErr()), false},
		"FAILED RECONCILE, throttled":                      {&model.Step{Kind: model.StepReconcileHTTPAPI, Status: model.StepFailed}, step(throttleErr()), false},
		"FAILED SYNC_TRIGGERS, throttled":                  {&model.Step{Kind: model.StepSyncTriggers, Status: model.StepFailed}, step(throttleErr()), false},
		"FAILED ENSURE_IAM, denied":                        {&model.Step{Kind: model.StepEnsureIAM, Status: model.StepFailed}, step(deniedErr("PutPolicy")), false},
		"FAILED RECONCILE, denied":                         {&model.Step{Kind: model.StepReconcileHTTPAPI, Status: model.StepFailed}, step(deniedErr("PromoteStage")), false},
		"FAILED SYNC_TRIGGERS, denied":                     {&model.Step{Kind: model.StepSyncTriggers, Status: model.StepFailed}, step(deniedErr("PutTargets")), false},
		"FAILED ENSURE_IAM, not applied after throttle":    {&model.Step{Kind: model.StepEnsureIAM, Status: model.StepFailed}, step(errors.Join(engine.ErrNotApplied, throttleErr())), false},
		"FAILED RECONCILE, not applied after throttle":     {&model.Step{Kind: model.StepReconcileHTTPAPI, Status: model.StepFailed}, step(errors.Join(engine.ErrNotApplied, throttleErr())), false},
		"FAILED SYNC_TRIGGERS, not applied after throttle": {&model.Step{Kind: model.StepSyncTriggers, Status: model.StepFailed}, step(errors.Join(engine.ErrNotApplied, throttleErr())), false},
		"FAILED single call, not applied after throttle":   {&model.Step{Kind: model.StepUpdateAlias, Status: model.StepFailed}, step(errors.Join(engine.ErrNotApplied, throttleErr())), true},
		"FAILED single call, throttled":                    {&model.Step{Kind: model.StepPublishVersion, Status: model.StepFailed}, step(throttleErr()), true},
	} {
		x := &executor{failedRow: tc.row}
		if got := x.stepNotApplied(tc.err); got != tc.want {
			t.Errorf("%s: stepNotApplied = %v, want %v", name, got, tc.want)
		}
	}
}

// A throttle of a DynamoDB write is not AWS refusing a call, even when it travels in the same error as a failed step.
func TestDefiniteRejectionNeverCountsAThrottledLedgerWrite(t *testing.T) {
	exhausted := engine.Policy{MaxAttempts: 1}.RunWrite(t.Context(), &wrClock{}, func() error { return throttleErr() }, nil)
	for name, err := range map[string]error{
		"the write alone":             &engine.WriteError{Seq: 3, Err: exhausted},
		"a failed step and the write": errors.Join(&engine.StepFailedError{Seq: 3, Err: throttleErr()}, exhausted),
	} {
		if definiteRejection(err) {
			t.Errorf("%s: definiteRejection = true, want false (the state store may hold the row)", name)
		}
	}
}

var errLostForBlockReason = errors.New("test: the response of the call was lost")

// A lost response nobody resolved is AWS_RESULT_UNKNOWN even when it did not come out of an engine step.
func TestBlockReasonOfALostResponse(t *testing.T) {
	telemetry.RegisterLostResponse(errLostForBlockReason)
	if got := blockReasonOf(fmt.Errorf("a read: %w", errLostForBlockReason)); got != model.BlockAWSResultUnknown {
		t.Fatalf("blockReasonOf = %s, want %s", got, model.BlockAWSResultUnknown)
	}
}

// With several lanes open, the block names the LOWEST open step even when the error names no step.
func TestFailedStepIsTheLowestOpenStepOfSeveralLanes(t *testing.T) {
	_, s, x := notMoved(t)
	lost := errors.New("connection reset by peer")
	unreadable := func(context.Context) (bool, string, error) { return false, "", errors.New("cannot read") }
	for _, fn := range []string{"x", "y"} {
		_, _ = s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: model.StepPublishVersion, Function: fn, Desired: "{}", Verify: unreadable,
			Call: func(context.Context) (string, error) { return "", lost }})
	}
	open := s.Kit.Engine.Open()
	if len(open) != 2 {
		t.Fatalf("open rows = %+v, want the two lanes", open)
	}
	seqs := []int64{stepSeq(open[0]), stepSeq(open[1])}
	if got, want := x.failedStep(errors.New("no step in this error")), slices.Min(seqs); got != want {
		t.Fatalf("failedStep = %d, want the lowest open step %d (open: %v)", got, want, seqs)
	}
}

// The pings of the final rounds of the direct flow are calls to AWS: each one runs the lease guard first (rule 5). The lease runs
// out (the renewer is frozen and the clock moves a whole lease) while the first round is in the call; the second round must not
// invoke anything, and the run ends BLOCKED LEASE_LOST with nothing restored.
func TestParallelSettlePingsRunTheLeaseGuardFirst(t *testing.T) {
	e, in, pl, d := parService(t, 2, 2)
	var moved, pinged atomic.Int32
	var once sync.Once
	pl.hook = func(method, _ string) error {
		if method == "UpdateAlias" {
			moved.Add(1)
		}
		return nil
	}
	for _, k := range []string{"f00", "f01"} {
		e.lam.SetInvokeHandler(e.names[k], "2", func(string, []byte) (fakes.InvokeResult, error) {
			if moved.Load() >= 2 {
				pinged.Add(1)
				once.Do(func() { e.clk.Advance(store.LeaseDuration) })
			}
			return fakes.InvokeResult{}, nil
		})
	}
	s := cdbRun(t, d, in)
	s.renewer.Stop()
	res, err := s.Execute()
	if rep := reportOfError(err, res, ""); rep.Reason != string(model.BlockLeaseLost) || rep.Result != string(model.OpBlocked) {
		t.Fatalf("report = %+v (%v), want BLOCKED LEASE_LOST", rep, err)
	}
	if n := pinged.Load(); n == 0 || n > 2 {
		t.Fatalf("%d settle pings, want only the first round (1 or 2 functions) before the lease ran out", n)
	}
}

// A function with no healthcheck is not pinged during a stage hold.
func TestParallelStageHoldDoesNotPingAFunctionWithoutHealthcheck(t *testing.T) {
	never := func(*env, string) fnSeries { return fnSeries{arrive: -1} } // the hold lasts the whole cap, with pings between polls
	e, in, _, d := pollService(t, 2, "dev", never)
	in.Resolved.PingInterval = 15 * time.Second
	in.Health = alias.Health{}
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	for _, k := range []string{"f00", "f01"} {
		for _, inv := range e.lam.Invocations(e.names[k]) {
			if inv.Version == "2" {
				t.Fatalf("%s: the new version was invoked (%+v) although no healthcheck is configured", k, inv)
			}
		}
	}
}

// The observation after a direct release (the watch) pings the new version every interval: each ping runs the lease guard first
// (rule 5). The lease runs out while the first ping of the watch is in the call; no second ping follows and the run ends with the
// lease error.
func TestParallelWatchRunsTheLeaseGuardBeforeEveryPing(t *testing.T) {
	cw := &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
	e, in, pl, d := stratService(t, 1, 2, "direct", cw)
	in.Resolved.Watch = 60 * time.Second // pings at 20 s and 40 s
	var moved, pinged atomic.Int32
	var once sync.Once
	pl.hook = func(method, _ string) error {
		if method == "UpdateAlias" {
			moved.Add(1)
		}
		return nil
	}
	e.lam.SetInvokeHandler(e.names["f00"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		if moved.Load() >= 1 && pinged.Add(1) == strategy.FinalPings+1 { // the settle rounds, then the first ping of the watch
			once.Do(func() { e.clk.Advance(store.LeaseDuration) })
		}
		return fakes.InvokeResult{}, nil
	})
	s := cdbRun(t, d, in)
	s.renewer.Stop()
	res, err := s.Execute()
	if !errors.Is(err, store.ErrLeaseExpired) && !errors.Is(err, store.ErrLeaseTooShort) {
		t.Fatalf("err = %v (%+v), want the lease that ran out", err, res)
	}
	if n := pinged.Load(); n != strategy.FinalPings+1 {
		t.Fatalf("%d pings after the move, want %d (the settle rounds and the first of the watch)", n, strategy.FinalPings+1)
	}
	if cw.dataCalls != 0 {
		t.Fatalf("%d CloudWatch window reads after the lease ran out, want none", cw.dataCalls)
	}
}
