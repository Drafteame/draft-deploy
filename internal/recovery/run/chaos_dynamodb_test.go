package run

// T1c (DEV-851), chaos annex "3. DynamoDB", rows CH-03.1 to CH-03.7, driven through the whole deploy
// (Deploy / Run + Execute / Resume) on the fakes of the testkit. DynamoDB fails through cdbDDB
// (chaos_dynamodb_helpers_test.go): throttling, timeouts, a 503, a lost answer, or the table gone for a
// while, on the writes that each row names.
//
// What every test checks, besides the outcome the row names:
//
//   - the ledger comes before AWS: Lambda is only mutated inside the window of an open step, after its
//     INTENT reached the table (cdbRequireLedgerBeforeAWS), whatever failed;
//   - the way out: a re-run (Resume, once the lease of the dead process expired) ends exactly like the same
//     deploy made by one process alone (same Lambda calls, same aliases, same ledger, same generation):
//     nothing is applied twice and nothing is skipped.
//
// The AWS SDK retries throttling and 5xx inside the DynamoDB client (config.go builds it from the default
// config) before an error reaches the code; the fake has no SDK, so what these tests pin is what the code
// does with the error that is left once the SDK has given up.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// CH-03.1: DynamoDB does not answer when the deploy starts. There is no reservation: the deploy fails without
// touching AWS (no Lambda call, no object, no row, STATE as it was). When DynamoDB comes back a re-run
// deploys exactly like the control.
func TestChaos_CH03_1_dynamodb_does_not_answer_at_start(t *testing.T) {
	want := cdbControl(t, "a")

	t.Run("the first read gets no answer", func(t *testing.T) {
		for name, requestID := range map[string]string{"without a request id": "", "with a request id": "req-0301"} {
			t.Run(name, func(t *testing.T) {
				e, h := cdbService(t, "a")
				d := newCdbDDB(e)
				before := e.cdbTake(t)
				d.setDown(true)
				in := e.execInput(h, "x1")
				in.RequestID = requestID

				rep, err := Deploy(t.Context(), e.execDeps(), in)
				d.setDown(false)

				if err == nil || errors.Is(err, ErrBusy) {
					t.Fatalf("err = %v, want the failure of the table", err)
				}
				if class := telemetry.ClassifyError(err); class != telemetry.ClassServer5xx {
					t.Fatalf("error class = %q, want the 5xx of DynamoDB: %v", class, err)
				}
				if rep.Result != "FAILED" || rep.ExitCode != ExitFailed || rep.OperationID != "" {
					t.Fatalf("report = %+v, want FAILED with exit code %d and no operation", rep, ExitFailed)
				}
				// No reservation: not even an attempt to write.
				if n := d.callsOf(cdbCall.isWrite); n != 0 {
					t.Fatalf("the deploy tried %d write(s) with the table down: there is nothing to reserve", n)
				}
				before.requireSame(t, "the deploy that never reached the table", e.cdbTake(t))
			})
		}
	})

	for name, fault := range map[string]cdbFault{"timeout": cdbTimeout, "503": cdbUnavailable} {
		t.Run("the reservation gets no answer ("+name+")", func(t *testing.T) {
			e, h := cdbService(t, "a")
			d := newCdbDDB(e)
			before := e.cdbTake(t)
			base := d.lambdaCount()
			rule := d.add("reservation", cdbReservation, fault, 0, 0)

			rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))

			if err == nil || rep.Result != "FAILED" || rep.ExitCode != ExitFailed || rep.OperationID != "" {
				t.Fatalf("Deploy = %+v, %v; want FAILED with exit code %d and no operation", rep, err, ExitFailed)
			}
			// The write is sent again only a bounded number of times, with no wait, and then the deploy gives up.
			if hits := rule.hitCount(d); hits < 1 || hits > maxUnknownRetries {
				t.Fatalf("the reservation was sent %d times, want 1 to %d", hits, maxUnknownRetries)
			}
			// Nothing was reserved: no lease, no operation, no request, and AWS was not touched.
			before.requireSame(t, "the deploy that could not reserve", e.cdbTake(t))
			if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.LeaseEpoch != 0 || st.ActiveOperationID != "" {
				t.Fatalf("STATE = %+v, want the service free", st)
			}

			// DynamoDB is back: a re-run deploys like the control.
			d.clear()
			rep, err = Deploy(t.Context(), e.execDeps(), e.execInput(h, "x2"))
			if err != nil || rep.ExitCode != ExitOK {
				t.Fatalf("re-run: %v (%+v)", err, rep)
			}
			e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "re-run after the outage", want)
			d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
		})
	}
}

// CH-03.2: the write of the INTENT fails. The INTENT is written BEFORE the call, so AWS was not touched by that
// step. The write is retried with a growing wait (the engine's policy); if it cannot be done the job fails.
// Re-run: the operation resumes where it was and ends like the control.
//
// DIVERGES from Annex A CH-03.2: the annex says level "Sola" and way out "Re-run"; the job fails and AWS is not
// touched, as the annex says, but the operation is left BLOCKED (the service BLOCKED, not free) until the re-run, with reason
// AWS_ERROR for throttling and AWS_RESULT_UNKNOWN for timeouts. The second reason is misleading here: the
// ledger has no INTENT for the step and nothing was sent to AWS, so no result is unknown. The way out is
// `resume` of the same operation (it works, below), not a plain new deploy. The owner decides whether a failed
// INTENT write should close the operation FAILED (the service free) instead of blocking it.
func TestChaos_CH03_2_intent_write_fails(t *testing.T) {
	want := cdbControl(t, "a")
	for _, tc := range []struct {
		name      string
		kind      model.StepKind
		fault     cdbFault
		reason    model.BlockReason
		confirmed int            // steps CONFIRMED before the one whose INTENT fails
		applied   map[string]int // Lambda calls the earlier steps made
	}{
		{"first step, timeout", model.StepUpdateCode, cdbTimeout, model.BlockAWSResultUnknown, 0, nil},
		{"first step, throttled", model.StepUpdateCode, cdbThrottle, model.BlockAWSError, 0, nil},
		{"the move of the alias, timeout", model.StepUpdateAlias, cdbTimeout, model.BlockAWSResultUnknown, 3, map[string]int{"UpdateFunctionCode": 1, "PublishVersion": 1}},
		{"the move of the alias, throttled (canceled transaction)", model.StepUpdateAlias, cdbThrottleTx, model.BlockAWSError, 3, map[string]int{"UpdateFunctionCode": 1, "PublishVersion": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, h := cdbService(t, "a")
			d := newCdbDDB(e)
			base := d.lambdaCount()
			mutBefore := e.lambdaMutationCounts()
			rule := d.add("intent", cdbStepIntent(tc.kind), tc.fault, 0, 0)
			rec, ctx := telemetrytest.NewRecorder(t)
			dd, _ := e.cdbDeps()

			rep, err := Deploy(ctx, dd, e.execInput(h, "x1"))

			if err == nil {
				t.Fatal("the deploy went on without recording the step")
			}
			// Retried with a growing wait, up to the limit of the policy.
			if hits := rule.hitCount(d); hits != engine.DefaultMaxAttempts {
				t.Fatalf("the INTENT was written %d times, want the %d attempts of the policy", hits, engine.DefaultMaxAttempts)
			}
			retries := cdbRetryEvents(t, rec)
			if len(retries) != engine.DefaultMaxAttempts-1 {
				t.Fatalf("retry events = %d, want %d", len(retries), engine.DefaultMaxAttempts-1)
			}
			for i, ms := range retries {
				if ms <= 0 || (i > 0 && ms < retries[i-1]) {
					t.Fatalf("waits between attempts = %v ms: want them to grow (equal jitter never shrinks them)", retries)
				}
			}
			// The step has no INTENT row, so nothing was sent to AWS for it: only the earlier steps made calls.
			wantMut := cdbPlus(mutBefore, tc.applied)
			if got := e.lambdaMutationCounts(); !equalCounts(got, wantMut) {
				t.Fatalf("Lambda mutations = %v, want %v: the step whose INTENT was never written touched AWS", got, wantMut)
			}
			rows := e.steps(t, rep.OperationID)
			if len(rows) != tc.confirmed {
				t.Fatalf("ledger = %v, want only the %d earlier steps (no row for the step that could not be recorded)", stepKinds(rows), tc.confirmed)
			}
			requireAllConfirmed(t, rows)
			if v := e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("the alias serves %q: the traffic must not have moved", v)
			}
			// BLOCKED with the reason of the error (see the divergence above).
			var be *BlockedError
			if !errors.As(err, &be) || rep.Result != "BLOCKED" || rep.ExitCode != ExitBlocked || rep.Reason != string(tc.reason) {
				t.Fatalf("err = %v, report = %+v, want BLOCKED %s", err, rep, tc.reason)
			}
			if st, op := e.state(t), e.op(t, rep.OperationID); st.Availability != model.AvailabilityBlocked || op.Status != model.OpBlocked || op.BlockReason != tc.reason || op.BlockedStep != 0 {
				t.Fatalf("state %+v op %+v, want BLOCKED with no step to blame", st, op)
			}
			d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())

			// DynamoDB is back; the re-run continues the same operation and ends like the control.
			d.clear()
			rrep, err := e.cdbRerun(t, dd, h)
			if err != nil || rrep.Result != "SUCCEEDED" || rrep.ExitCode != ExitOK || rrep.OperationID != rep.OperationID {
				t.Fatalf("re-run: %v (%+v)", err, rrep)
			}
			e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "re-run after the failed INTENT", want)
			e.cdbRequireClean(t, rep.OperationID)
			d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
		})
	}
}

// cdbPlus is a count plus what some calls added.
func cdbPlus(base, added map[string]int) map[string]int {
	out := map[string]int{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range added {
		out[k] += v
	}
	return out
}

func equalCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// cdbRetryEvents is the backoff of every retry event the recorder saw on the step spans, in ms.
func cdbRetryEvents(t *testing.T, rec *telemetrytest.Recorder) []int64 {
	t.Helper()
	var out []int64
	for _, sp := range rec.Named(telemetry.SpanStep) {
		for _, ev := range sp.EventsNamed(telemetry.EventRetry) {
			out = append(out, ev.Attrs["backoff_ms"].AsInt64())
		}
	}
	return out
}

// CH-03.3: AWS applied the change and the CONFIRMED cannot be written. The step stays INTENT and the process
// stops: it never goes on to the next step without confirming the previous one (the engine refuses it).
// The function has the change, the rest of the plan does not. Re-run: it asks AWS, sees the change applied,
// confirms it and goes on, without repeating the call.
//
// OBSERVATION (not in the annex): with an INTENT left open, the block reason says AWS_RESULT_UNKNOWN when the
// writes timed out or got a 503, but AWS_ERROR when DynamoDB throttled them, although the step is just as open
// (blockedStep names it). The documented rule of blockReasonOf says INTENT/UNKNOWN is AWS_RESULT_UNKNOWN.
func TestChaos_CH03_3_applied_but_the_confirmation_is_not_written(t *testing.T) {
	want := cdbControl(t, "a")
	for _, tc := range []struct {
		name    string
		kind    model.StepKind
		fault   cdbFault
		reason  model.BlockReason
		applied map[string]int // Lambda calls made up to and including the step
	}{
		{"UPDATE_CODE, timeout", model.StepUpdateCode, cdbTimeout, model.BlockAWSResultUnknown, map[string]int{"UpdateFunctionCode": 1}},
		{"PUBLISH_VERSION, 503", model.StepPublishVersion, cdbUnavailable, model.BlockAWSResultUnknown, map[string]int{"UpdateFunctionCode": 1, "PublishVersion": 1}},
		{"UPDATE_ALIAS, timeout", model.StepUpdateAlias, cdbTimeout, model.BlockAWSResultUnknown, map[string]int{"UpdateFunctionCode": 1, "PublishVersion": 1, "UpdateAlias": 1}},
		{"UPDATE_ALIAS, throttled", model.StepUpdateAlias, cdbThrottle, model.BlockAWSError, map[string]int{"UpdateFunctionCode": 1, "PublishVersion": 1, "UpdateAlias": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, h := cdbService(t, "a")
			d := newCdbDDB(e)
			base := d.lambdaCount()
			mutBefore := e.lambdaMutationCounts()
			rule := d.add("confirmation", cdbStepClose(model.StepConfirmed, tc.kind), tc.fault, 0, 0)
			dd, _ := e.cdbDeps()
			s := cdbRun(t, dd, e.execInput(h, "x1"))

			res, err := s.Execute()

			if err == nil {
				t.Fatal("the deploy went on although it could not confirm the step")
			}
			// Retried with the policy; the executor may try to resolve a pending move once more, with a policy of its own.
			if hits := rule.hitCount(d); hits < engine.DefaultMaxAttempts || hits%engine.DefaultMaxAttempts != 0 {
				t.Fatalf("the CONFIRMED was written %d times, want whole rounds of the %d attempts of the policy", hits, engine.DefaultMaxAttempts)
			}
			// AWS has the change of the step, once, and nothing after it.
			wantMut := cdbPlus(mutBefore, tc.applied)
			if got := e.lambdaMutationCounts(); !equalCounts(got, wantMut) {
				t.Fatalf("Lambda mutations = %v, want %v: the change must be applied once and nothing may follow it", got, wantMut)
			}
			// The ledger: everything CONFIRMED up to the step, the step INTENT, nothing after it.
			rows := e.steps(t, res.OpID)
			last := rows[len(rows)-1]
			if last.Kind != tc.kind || last.Status != model.StepIntent {
				t.Fatalf("ledger tail = %s %s, want %s left INTENT", last.Kind, last.Status, tc.kind)
			}
			for _, r := range rows[:len(rows)-1] {
				if r.Status != model.StepConfirmed {
					t.Fatalf("step %s (%s) is %s, only the last one may be open", r.SK, r.Kind, r.Status)
				}
			}
			// The process stops: the engine refuses the next step while the previous one is not CONFIRMED, and
			// it does not even call AWS.
			called := false
			_, gerr := s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: model.StepPreflight, Function: "x", Desired: "{}",
				Call: func(context.Context) (string, error) { called = true; return "", nil }})
			var pc *engine.PreviousNotConfirmedError
			if !errors.As(gerr, &pc) || called || pc.Seq != int64(len(rows)) || pc.Status != model.StepIntent {
				t.Fatalf("next step: %v (called=%v), want PreviousNotConfirmedError on step %d", gerr, called, len(rows))
			}
			// BLOCKED, naming the step, with the reason of the error (see the observation above).
			var be *BlockedError
			if !errors.As(err, &be) || be.Reason != tc.reason || res.Status != model.OpBlocked || res.BlockStep != int64(len(rows)) {
				t.Fatalf("err = %v, result = %+v, want BLOCKED %s at step %d", err, res, tc.reason, len(rows))
			}
			if st := e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID != res.OpID {
				t.Fatalf("STATE = %+v", st)
			}
			d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())

			// Re-run: it reads AWS, finds the change applied, confirms it and finishes. No call is repeated.
			d.clear()
			s.Finish(err)
			rrep, err := e.cdbRerun(t, dd, h)
			if err != nil || rrep.Result != "SUCCEEDED" || rrep.OperationID != res.OpID {
				t.Fatalf("re-run: %v (%+v)", err, rrep)
			}
			e.cdbFacts(t, res.OpID, "a").requireEqual(t, "re-run after the lost confirmation", want)
			e.cdbRequireClean(t, res.OpID)
			d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
		})
	}

	// The other half of the row: the CONFIRMED, or the INTENT, WAS written and only its answer was lost. Resending the
	// same write is recognized as our own (the row already holds what the write sets): nothing stops, no step is
	// written twice and no AWS call is repeated.
	t.Run("the answer of an applied write is lost: it is recognized and nothing stops", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		base := d.lambdaCount()
		rule := d.add("lost answers", cdbAnyStepWrite, cdbLostResponse, 0, 0)
		rule.period = 2 // the write is applied and its answer lost; the resend goes through
		rec, ctx := telemetrytest.NewRecorder(t)

		rep, err := Deploy(ctx, e.execDeps(), e.execInput(h, "x1"))

		if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK {
			t.Fatalf("Deploy = %+v, %v: the lost answer of an applied write must not stop the deploy", rep, err)
		}
		e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "lost answers of the ledger", want)
		e.cdbRequireClean(t, rep.OperationID)
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
		// Every INTENT and every CONFIRMED was recognized as our own write on the second try.
		for _, name := range []telemetry.SpanName{telemetry.SpanStepIntent, telemetry.SpanStepConfirm} {
			spans := rec.Named(name)
			if len(spans) != len(e.steps(t, rep.OperationID)) {
				t.Fatalf("%s spans = %d, ledger rows = %d", name, len(spans), len(e.steps(t, rep.OperationID)))
			}
			for _, sp := range spans {
				sp.RequireAttr(t, "db.own_write", true)
				sp.RequireAttr(t, "db.condition_failed", true)
			}
		}
	})
}

// CH-03.4: DynamoDB goes down for minutes in the middle of a deploy of several functions. The process stops at the
// last confirmed step (the step in flight stays INTENT, the operation RUNNING and the service BUSY: not even the
// block can be written), and AWS is not touched while the table is down. The traffic is mixed between functions
// (a on the new version, b on the old one), never within one function. Re-run when it comes back: the deploy
// continues, or it reverts with `rollback`; both end in a state a person can read.
func TestChaos_CH03_4_dynamodb_goes_down_in_the_middle_of_a_deploy(t *testing.T) {
	want := cdbControl(t, "a", "b")

	// outage runs the deploy of a and b and takes the table down while b is being preflighted (a is already on the
	// new version). It returns the environment after the process stopped, with DynamoDB back.
	type stopped struct {
		e    *env
		h    string
		d    *cdbDDB
		s    *Session
		res  *Result
		err  error
		base int // Lambda mutations before the deploy
	}
	outage := func(t *testing.T) stopped {
		t.Helper()
		e, h := cdbService(t, "a", "b")
		d := newCdbDDB(e)
		base := d.lambdaCount()
		s := cdbRun(t, e.execDeps(), e.execInput(h, "x1"))
		mutAtOutage := -1
		e.lam.SetInvokeHandler(e.names["b"], "2", func(string, []byte) (fakes.InvokeResult, error) {
			mutAtOutage = d.lambdaCount()
			d.setDown(true)
			return fakes.InvokeResult{}, nil
		})
		res, err := s.Execute()
		d.setDown(false) // minutes later
		e.lam.SetInvokeHandler(e.names["b"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
		if err == nil {
			t.Fatal("the deploy ended well with the table down")
		}
		if mutAtOutage < 0 {
			t.Fatal("the table never went down: the test did not reach the preflight of b")
		}
		if got := d.lambdaCount(); got != mutAtOutage {
			t.Fatalf("AWS was mutated while DynamoDB was down: %d -> %d calls", mutAtOutage, got)
		}
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
		return stopped{e: e, h: h, d: d, s: s, res: res, err: err, base: base}
	}

	// requireStopped checks what the process left: the last confirmed step, the mix and the open operation.
	requireStopped := func(t *testing.T, e *env, s *Session, res *Result, err error) {
		t.Helper()
		// The block could not be written: the operation is still RUNNING and the report says IN_PROGRESS. The reason
		// is the error that stopped it: the ledger write that ran out of attempts, or the renewal of the lease
		// that could not be done meanwhile (the work context is canceled before the lease expires).
		rep := reportOfError(err, res, "")
		if rep.Result != "IN_PROGRESS" || rep.ExitCode != ExitInProgress || res.Status != model.OpRunning ||
			(res.BlockReason != model.BlockAWSResultUnknown && res.BlockReason != model.BlockLeaseLost) {
			t.Fatalf("report = %+v, result = %+v, want IN_PROGRESS (exit %d) with the operation RUNNING", rep, res, ExitInProgress)
		}
		rows := e.steps(t, res.OpID)
		last := rows[len(rows)-1]
		if last.Kind != model.StepPreflight || last.Status != model.StepIntent || last.Function != e.names["b"] {
			t.Fatalf("ledger tail = %s %s of %s, want the preflight of b left INTENT", last.Kind, last.Status, last.Function)
		}
		for _, r := range rows[:len(rows)-1] {
			if r.Status != model.StepConfirmed {
				t.Fatalf("step %s (%s) is %s, only the last one may be open", r.SK, r.Kind, r.Status)
			}
		}
		// The mix is between functions: a on the new version, b on the old one, and neither splits its traffic.
		if a, b := e.aliasVersion(t, "a"), e.aliasVersion(t, "b"); a != "2" || b != "1" {
			t.Fatalf("aliases a=%s b=%s, want a on the new version and b on the old one", a, b)
		}
		e.cdbNoSplit(t, "a")
		e.cdbNoSplit(t, "b")
		if st := e.state(t); st.Availability != model.AvailabilityBusy || st.ActiveOperationID != res.OpID || st.LeaseOwner == "" {
			t.Fatalf("STATE = %+v, want the service BUSY under the lease of the process that stopped", st)
		}
		if op := e.op(t, res.OpID); op.Status != model.OpRunning {
			t.Fatalf("OP = %+v, want RUNNING", op)
		}
	}

	t.Run("re-run when it comes back: the deploy continues", func(t *testing.T) {
		o := outage(t)
		e, h, d, s, res, base := o.e, o.h, o.d, o.s, o.res, o.base
		requireStopped(t, e, s, res, o.err)

		s.Finish(o.err)
		rrep, err := e.cdbRerun(t, e.execDeps(), h)
		if err != nil || rrep.Result != "SUCCEEDED" || rrep.ExitCode != ExitOK || rrep.OperationID != res.OpID {
			t.Fatalf("re-run: %v (%+v)", err, rrep)
		}
		e.cdbFacts(t, res.OpID, "a", "b").requireEqual(t, "re-run after the outage", want)
		e.cdbRequireClean(t, res.OpID)
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
	})

	t.Run("re-run when it comes back: the deploy reverts", func(t *testing.T) {
		o := outage(t)
		e, d, s, res, base := o.e, o.d, o.s, o.res, o.base
		requireStopped(t, e, s, res, o.err)

		s.Finish(o.err)
		e.clk.Advance(store.LeaseDuration + time.Minute)
		gh := fakes.NewGitHub()
		gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
		rres, rerr := recover.Rollback(t.Context(), recover.RollbackDeps{
			Store: e.store, Baseline: e.bl, GitHub: gh, Clock: e.clk, Sleep: e.clk.Sleep,
			Clients: recover.RollbackClients{Lambda: e.lam, Invoker: e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: stubLister{}},
		}, recover.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: resumeOwner(t), SkipHealthcheck: true})
		if rerr != nil || rres.Status != model.OpRolledBack || rres.OpID != res.OpID {
			t.Fatalf("rollback: %v (%+v)", rerr, rres)
		}
		// Both functions are on the old version, the service is free and the operation closed ROLLED_BACK.
		for _, k := range []string{"a", "b"} {
			if v := e.aliasVersion(t, k); v != "1" {
				t.Fatalf("after the rollback %s serves %q, want the old version", k, v)
			}
			e.cdbNoSplit(t, k)
		}
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Generation != 2 {
			t.Fatalf("STATE = %+v, want the service free", st)
		}
		if op := e.op(t, res.OpID); op.Status != model.OpRolledBack {
			t.Fatalf("OP = %+v, want ROLLED_BACK", op)
		}
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
	})
}

// CH-03.5: DynamoDB throttles writes. The ledger writes are retried with a growing wait (the engine's policy) and
// the deploy goes on: it ends like the control, no AWS call is repeated, and the retries are visible in the step
// span (step.retry.count, step.retry.backoff_ms). A DynamoDB throttle is not an AWS throttle: it does not count
// in step.throttled.count.
func TestChaos_CH03_5_dynamodb_throttles_the_writes(t *testing.T) {
	want := cdbControl(t, "a")

	for name, fault := range map[string]cdbFault{"ProvisionedThroughputExceeded": cdbThrottle, "canceled transaction with ThrottlingError": cdbThrottleTx} {
		t.Run("the ledger, "+name, func(t *testing.T) {
			e, h := cdbService(t, "a")
			d := newCdbDDB(e)
			base := d.lambdaCount()
			// Every ledger write is throttled twice and gets through on its third try.
			rule := d.add("ledger", cdbAnyStepWrite, fault, 0, 0)
			rule.period = 3
			rec, ctx := telemetrytest.NewRecorder(t)

			rep, err := Deploy(ctx, e.execDeps(), e.execInput(h, "x1"))

			if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK {
				t.Fatalf("Deploy = %+v, %v: a throttled write must be transparent", rep, err)
			}
			e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "throttled ledger", want)
			e.cdbRequireClean(t, rep.OperationID)
			d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
			rows := e.steps(t, rep.OperationID)
			spans := rec.Named(telemetry.SpanStep)
			if len(spans) != len(rows) {
				t.Fatalf("step spans = %d, ledger rows = %d", len(spans), len(rows))
			}
			for _, sp := range spans {
				// Two throttled attempts of the INTENT and two of the CONFIRMED.
				sp.RequireAttr(t, "step.retry.count", 4)
				sp.RequireAttr(t, "step.throttled.count", 0)
				if v, _ := sp.Attr("step.retry.backoff_ms"); v.AsInt64() <= 0 {
					t.Fatalf("span %s: step.retry.backoff_ms = %d, want a wait between attempts", sp.String("step.kind"), v.AsInt64())
				}
			}
		})
	}

	t.Run("the renewal of the lease", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		base := d.lambdaCount()
		renewal := func(c cdbCall) bool {
			return c.op == "UpdateItem" && c.anyWrite(func(w cdbWrite) bool { return w.sk == model.SKState })
		}
		rule := d.add("renewal", renewal, cdbThrottle, 0, 3)
		s := cdbRun(t, e.execDeps(), e.execInput(h, "x1"))
		// The renewal is retried a few seconds later: after three throttled ones it gets through.
		deadline := time.After(10 * time.Second)
		for rule.hitCount(d) < 3 {
			select {
			case <-deadline:
				t.Fatalf("the renewal was throttled %d times, want 3", rule.hitCount(d))
			default:
				time.Sleep(time.Millisecond)
			}
		}
		res, err := s.Execute()
		if err != nil || res.Status != model.OpSucceeded {
			t.Fatalf("Execute = %+v, %v: the throttled renewal must not stop the work", res, err)
		}
		if cause := context.Cause(s.Ctx); cause != nil && errors.Is(cause, ErrRenewalFailed) {
			t.Fatalf("the work context was canceled by the renewal: %v", cause)
		}
		e.cdbFacts(t, res.OpID, "a").requireEqual(t, "throttled renewal", want)
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
	})

	// DIVERGES from Annex A CH-03.5: the annex says "retries with a wait, transparent", and that holds for the ledger
	// writes only. The engine retries the ledger writes with a wait, as above. The other writes (the reservation, the FUNCTION
	// rows, the alias baselines before the first move, the operation phase, the close) are sent again only after a
	// LOST ANSWER (maxUnknownRetries, with no wait); a throttle is not retried by the code: it relies on the AWS SDK
	// retryer of the DynamoDB client, which the fake does not have. So when one throttle gets through the SDK:
	//
	//   - at the reservation the deploy fails (FAILED, exit 1) having touched nothing;
	//   - at the alias baselines or the operation phase the operation BLOCKS (AWS_ERROR) before any change, and a
	//     resume continues it;
	//   - at the FUNCTION rows (the plan) the operation BLOCKS (AWS_ERROR) before any change and `resume` REFUSES it
	//     ("never completed its plan"): the only way out is `adopt`, and then the package is stale (below);
	//   - at the close, after every step was applied, the operation BLOCKS (AWS_ERROR) with AWS as the control
	//     left it, and a resume closes it without repeating a call.
	//
	// The owner decides whether those writes should retry throttling with a wait like the ledger does.
	t.Run("a throttle at the FUNCTION rows needs adopt", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		before := e.cdbTake(t)
		rule := d.add("once", cdbFunctionRows, cdbThrottleTx, 0, 1)

		rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))

		if rule.hitCount(d) != 1 || err == nil || rep.Result != "BLOCKED" || rep.Reason != string(model.BlockAWSError) {
			t.Fatalf("hits = %d, report = %+v, err = %v, want BLOCKED AWS_ERROR", rule.hitCount(d), rep, err)
		}
		if !equalCounts(e.lambdaMutationCounts(), before.mutations) {
			t.Fatalf("Lambda was mutated: %v -> %v", before.mutations, e.lambdaMutationCounts())
		}
		// Resume refuses an operation that stopped before its plan was complete; a plain deploy finds the service blocked.
		rrep, rerr := e.cdbRerun(t, e.execDeps(), h)
		var refusal *recover.ResumeRefusalError
		if rerr == nil || !errors.As(rerr, &refusal) || rrep.ExitCode != ExitFailed {
			t.Fatalf("resume = %+v, %v, want it refused (the operation never completed its plan)", rrep, rerr)
		}
		drep, derr := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x2"))
		if !errors.Is(derr, ErrServiceBlocked) || drep.ExitCode != ExitBlocked {
			t.Fatalf("deploy of the blocked service = %+v, %v, want ErrServiceBlocked", drep, derr)
		}
		// adopt frees it (AWS is what it was: nothing changed), as a new generation: the package of generation 1 is stale.
		ares, aerr := e.cdbAdopt(t)
		if aerr != nil || ares.Generation != 2 {
			t.Fatalf("adopt = %+v, %v", ares, aerr)
		}
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.Generation != 2 {
			t.Fatalf("STATE = %+v, want the service free at generation 2", st)
		}
		srep, serr := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x3"))
		var stale *planner.StalePackageError
		if !errors.As(serr, &stale) || srep.ExitCode != ExitFailed {
			t.Fatalf("deploy of the same package after adopt = %+v, %v, want the stale package (it was prepared for generation 1)", srep, serr)
		}
	})

	t.Run("the writes that are not the ledger are not retried by the code", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			match     func(cdbCall) bool
			reserved  bool // the reservation was written
			untouched bool // Lambda was not touched
		}{
			{"reservation", cdbReservation, false, true},
			{"alias baseline before the first move", cdbBaselineRows, true, true},
			{"operation phase before the first move", cdbOpWrite, true, true},
			{"close", cdbClose, true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, h := cdbService(t, "a")
				d := newCdbDDB(e)
				before := e.cdbTake(t)
				base := d.lambdaCount()
				rule := d.add("once", tc.match, cdbThrottleTx, 0, 1)

				rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))

				if rule.hitCount(d) != 1 || err == nil {
					t.Fatalf("hits = %d, err = %v: the single throttle did not stop the deploy (the code retries it now?)", rule.hitCount(d), err)
				}
				if !tc.reserved {
					if rep.Result != "FAILED" || rep.ExitCode != ExitFailed {
						t.Fatalf("report = %+v, want FAILED (exit %d)", rep, ExitFailed)
					}
					before.requireSame(t, "the throttled reservation", e.cdbTake(t))
					return
				}
				if rep.Result != "BLOCKED" || rep.Reason != string(model.BlockAWSError) || rep.ExitCode != ExitBlocked {
					t.Fatalf("report = %+v, want BLOCKED AWS_ERROR", rep)
				}
				if tc.untouched && !equalCounts(e.lambdaMutationCounts(), before.mutations) {
					t.Fatalf("Lambda was mutated before the throttled write: %v -> %v", before.mutations, e.lambdaMutationCounts())
				}
				d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
				// The way out is the same as for any block: resume. It finishes without repeating a call.
				rrep, err := e.cdbRerun(t, e.execDeps(), h)
				if err != nil || rrep.Result != "SUCCEEDED" || rrep.ExitCode != ExitOK {
					t.Fatalf("resume: %v (%+v)", err, rrep)
				}
				e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "resume after the throttled write", want)
				e.cdbRequireClean(t, rep.OperationID)
			})
		}
	})
}

// CH-03.6: two processes write at once. Every write carries the current leaseEpoch (the fence of STATE joins every
// transaction): the write of the old process is rejected, and it learns it lost the lease. Lambda knows nothing of
// our lease, so the order that protects it is the ledger: the INTENT (fenced) comes before every call, so a process
// that was taken over cannot even start a step.
func TestChaos_CH03_6_two_processes_write_at_once(t *testing.T) {
	want := cdbControl(t, "a")
	thief := func(t *testing.T) store.Owner {
		t.Helper()
		o, err := store.NewOwner(9999, 1, "thief")
		if err != nil {
			t.Fatal(err)
		}
		return o
	}

	t.Run("a frozen process wakes up after a takeover: its first write is rejected", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		base := d.lambdaCount()
		s := cdbRun(t, e.execDeps(), e.execInput(h, "x1"))
		s.renewer.Stop() // frozen: it does not renew
		// Another process takes the turn (its clock says the lease expired): epoch 2.
		e.cdbTakeOver(t, thief(t))
		mut, rows := e.lambdaMutationCounts(), e.ddb.Len()

		res, err := s.Execute() // the old process wakes up and goes on as if nothing happened

		if !errors.Is(err, store.ErrLeaseLost) || errors.Is(err, ErrBlocked) {
			t.Fatalf("err = %v, want the lease lost (and no block: it cannot write one)", err)
		}
		if got := e.lambdaMutationCounts(); !equalCounts(got, mut) {
			t.Fatalf("the old process changed AWS: %v -> %v", mut, got)
		}
		if got := e.ddb.Len(); got != rows {
			t.Fatalf("the old process wrote: %d rows -> %d", rows, got)
		}
		rep := reportOfError(err, res, "")
		if rep.Result != "IN_PROGRESS" || rep.ExitCode != ExitInProgress || rep.Reason != string(model.BlockLeaseLost) {
			t.Fatalf("report = %+v", rep)
		}
		st := e.state(t)
		if st.LeaseOwner != "9999/1/thief" || st.LeaseEpoch != 2 || st.Availability != model.AvailabilityBusy {
			t.Fatalf("STATE = %+v, want the thief's turn untouched", st)
		}
		if op := e.op(t, res.OpID); op.Status != model.OpPending || len(e.steps(t, res.OpID)) != 0 {
			t.Fatalf("OP = %+v with %d steps: the old process must leave no trace", op, len(e.steps(t, res.OpID)))
		}
		if gerr := s.Lease.Guard(); !errors.Is(gerr, store.ErrLeaseLost) {
			t.Fatalf("Guard = %v, want ErrLeaseLost from now on", gerr)
		}
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
	})

	t.Run("taken over while its step is in flight: the confirmation is rejected and the step stays INTENT", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		base := d.lambdaCount()
		dd, lam := e.cdbDeps()
		s := cdbRun(t, dd, e.execInput(h, "x1"))
		// AWS applies the code and, before the process writes its CONFIRMED, another process takes the turn.
		s.renewer.Stop() // frozen: it does not renew
		lam.afterNext("UpdateFunctionCode", func() { e.cdbTakeOver(t, thief(t)) })
		res, err := s.Execute()

		if !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("err = %v, want the lease lost", err)
		}
		// The call that was already going out went out (Lambda does not know the lease: CH-01.6), once, and nothing else did.
		if got, want := e.lambdaMutationCounts(), cdbPlus(map[string]int{"CreateAlias": 1, "CreateFunction": 1, "PublishVersion": 1}, map[string]int{"UpdateFunctionCode": 1}); !equalCounts(got, want) {
			t.Fatalf("Lambda mutations = %v, want %v", got, want)
		}
		rows := e.steps(t, res.OpID)
		if len(rows) != 1 || rows[0].Kind != model.StepUpdateCode || rows[0].Status != model.StepIntent || rows[0].LeaseEpoch != 1 {
			t.Fatalf("ledger = %+v, want the one INTENT the old process wrote under epoch 1 and nothing after it", rows)
		}
		rep := reportOfError(err, res, "")
		if rep.Result != "IN_PROGRESS" || rep.ExitCode != ExitInProgress || rep.Reason != string(model.BlockLeaseLost) || res.Status != model.OpRunning {
			t.Fatalf("report = %+v, result = %+v", rep, res)
		}
		if st := e.state(t); st.LeaseOwner != "9999/1/thief" || st.LeaseEpoch != 2 {
			t.Fatalf("STATE = %+v, want the thief's turn", st)
		}
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())

		// The next process resolves the step against AWS and finishes; the turn keeps counting up.
		s.Finish(err)
		e.clk.Advance(store.LeaseDuration + 20*time.Minute)
		in, gh := e.resumeInput(t, h)
		gh.SetRun(resumeRepo, 9999, 1, awsapi.RunCompleted)
		rrep, rerr := Resume(t.Context(), e.execDeps(), in)
		if rerr != nil || rrep.Result != "SUCCEEDED" || rrep.OperationID != res.OpID {
			t.Fatalf("resume: %v (%+v)", rerr, rrep)
		}
		e.cdbFacts(t, res.OpID, "a").requireEqual(t, "resume after the old process was taken over", want)
		e.cdbRequireClean(t, res.OpID)
		after := e.steps(t, res.OpID)
		if after[0].Status != model.StepConfirmed || after[0].LeaseEpoch != 1 {
			t.Fatalf("step 1 = %+v, want it confirmed by the new turn without losing the epoch it was written under", after[0])
		}
		if st := e.state(t); st.LeaseEpoch != 3 {
			t.Fatalf("leaseEpoch = %d, want 3 (acquire, takeover, takeover)", st.LeaseEpoch)
		}
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
	})

	t.Run("its renewal is rejected: it learns it lost the lease and its work stops", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		base := d.lambdaCount()
		s := cdbRun(t, e.execDeps(), e.execInput(h, "x1"))
		e.cdbTakeOver(t, thief(t))
		select {
		case <-s.Ctx.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("the work of the old process was never stopped")
		}
		cause := context.Cause(s.Ctx)
		if !errors.Is(cause, ErrRenewalFailed) || !errors.Is(cause, store.ErrLeaseLost) {
			t.Fatalf("cause = %v, want the renewal refused by the fence", cause)
		}
		if gerr := s.Lease.Guard(); !errors.Is(gerr, store.ErrLeaseLost) {
			t.Fatalf("Guard = %v", gerr)
		}
		mut, rows := e.lambdaMutationCounts(), e.ddb.Len()
		if _, err := s.Execute(); err == nil {
			t.Fatal("the old process executed its plan")
		}
		if got := e.lambdaMutationCounts(); !equalCounts(got, mut) || e.ddb.Len() != rows {
			t.Fatalf("the old process left a trace: %v -> %v, %d -> %d rows", mut, got, rows, e.ddb.Len())
		}
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
	})

	t.Run("both write at the same moment: only the current turn lands", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		base := d.lambdaCount()
		old := cdbRun(t, e.execDeps(), e.execInput(h, "x1"))
		old.renewer.Stop()
		// The old process is released the instant the new one has taken the turn, so from then on both of them write.
		taken := make(chan struct{})
		var once sync.Once
		d.afterWrite(func(c cdbCall) {
			if cdbPutStep(model.StepTakeover)(c) {
				once.Do(func() { close(taken) })
			}
		})
		var (
			wg      sync.WaitGroup
			oldErr  error
			newRep  Report
			newErr  error
			oldDone = make(chan struct{})
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer close(oldDone)
			select {
			case <-taken:
			case <-time.After(10 * time.Second):
				oldErr = errors.New("the new process never took the turn")
				return
			}
			_, oldErr = old.Execute()
		}()
		go func() {
			defer wg.Done()
			in, _ := e.resumeInput(t, h)
			dd := e.execDeps()
			dd.Store = e.cdbSkewStore(t, 10*time.Minute)
			newRep, newErr = Resume(t.Context(), dd, in)
		}()
		wg.Wait()

		if !errors.Is(oldErr, store.ErrLeaseLost) {
			t.Fatalf("old process: %v, want the lease lost", oldErr)
		}
		if newErr != nil || newRep.Result != "SUCCEEDED" || newRep.ExitCode != ExitOK {
			t.Fatalf("new process: %v (%+v)", newErr, newRep)
		}
		// Whatever the order of their writes, what landed is exactly what one process alone does.
		e.cdbFacts(t, newRep.OperationID, "a").requireEqual(t, "two processes at once", want)
		e.cdbRequireClean(t, newRep.OperationID)
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
	})
}

// CH-03.7: somebody deletes or corrupts rows by hand. The history of that service is lost, Lambda stays intact and
// the traffic does not change: nothing in the code touches AWS because of a row that is gone or unreadable, and
// what cannot be understood is refused, not guessed.
//
// UNTESTABLE here (reported, not faked): the "Hueco" half of the row, that task I1 covers it. I1 is the
// Terraform of the table in the infrastructure repository (point-in-time recovery and deletion protection); this
// repository has no table definition and the DynamoDB fake has no table properties (awsapi.DynamoDB has no
// DescribeTable or DeleteTable), so "the table cannot be deleted and can be restored" cannot be tested without AWS.
// What is tested is what the code does with the damage.
//
// DIVERGES from Annex A CH-03.7: the annex says "restore, or adopt to start again from what is in AWS", but adopt
// is not a way out when the OPERATION row was deleted (it answers "nothing to adopt: the operation has no row: use resume", and
// resume answers "row not found"), nor when STATE is missing (adopt: "no recorded state"; only a plain deploy
// restarts the service, as a new one, below). With the OP row gone the service stays BLOCKED until the table is
// restored (I1) or the row is written back by hand.
func TestChaos_CH03_7_rows_deleted_or_corrupted_by_hand(t *testing.T) {
	// blocked leaves an operation BLOCKED at its first step (the code of a was applied, the CONFIRMED was not written).
	blocked := func(t *testing.T) (*env, string, string) {
		t.Helper()
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		d.add("confirmation", cdbStepClose(model.StepConfirmed, model.StepUpdateCode), cdbTimeout, 0, 0)
		rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
		var be *BlockedError
		if !errors.As(err, &be) {
			t.Fatalf("setup: the deploy did not block: %v (%+v)", err, rep)
		}
		d.clear()
		return e, h, rep.OperationID
	}

	t.Run("STATE deleted: the service starts again from what is in AWS", func(t *testing.T) {
		e, h := cdbService(t, "a")
		rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
		if err != nil || rep.ExitCode != ExitOK {
			t.Fatalf("first deploy: %v (%+v)", err, rep)
		}
		e.codes["a"] = "code-a2" // the fixture knows the code AWS has now
		first := rep.OperationID
		mut := e.lambdaMutationCounts()

		e.cdbDelete(t, model.SKState)

		if !equalCounts(e.lambdaMutationCounts(), mut) || e.aliasVersion(t, "a") != "2" {
			t.Fatal("deleting a row changed Lambda")
		}
		// adopt has nothing to start from without STATE (DIVERGES from Annex A CH-03.7, see above).
		if _, aerr := e.cdbAdopt(t); !errors.Is(aerr, recover.ErrNotAdoptable) {
			t.Fatalf("adopt without STATE: %v, want it refused", aerr)
		}
		// The next deploy finds no STATE: it is a new service for it. A package for a service that was never deployed
		// (no base generation) onboards it from AWS (OP#op-0 ADOPTED, baseline 1) and deploys over that.
		h2 := e.uploadPkg(nil, pkgFn{key: "a", code: "code-a3"})
		rep2, err := Deploy(t.Context(), e.execDeps(), e.execInput(h2, "x2"))
		if err != nil || rep2.ExitCode != ExitOK || rep2.ClosedGeneration != 2 {
			t.Fatalf("deploy after the loss: %v (%+v)", err, rep2)
		}
		if op0 := e.op(t, store.OnboardOpID); op0.Kind != model.OpKindOnboard || op0.Status != model.OpAdopted {
			t.Fatalf("OP#op-0 = %+v, want the onboarding that restarted the service", op0)
		}
		// The history is gone: the generation counts again from the onboarding, and the old operation is an orphan row.
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.Generation != 2 || st.ActiveOperationID != "" {
			t.Fatalf("STATE = %+v", st)
		}
		if _, err := e.store.GetOp(t.Context(), rPK, first); err != nil {
			t.Fatalf("the old operation row is still there but nothing points at it: %v", err)
		}
		if v := e.aliasVersion(t, "a"); v != "3" {
			t.Fatalf("the alias serves %q, want the new version", v)
		}
	})

	t.Run("STATE corrupted: the deploy is refused and AWS is not touched", func(t *testing.T) {
		for name, item := range map[string]map[string]ddbtypes.AttributeValue{
			"a generation that is not a number": {
				"SK": &ddbtypes.AttributeValueMemberS{Value: model.SKState}, "availability": &ddbtypes.AttributeValueMemberS{Value: "AVAILABLE"},
				"generation": &ddbtypes.AttributeValueMemberS{Value: "one"}},
			"an availability nobody knows": {
				"SK": &ddbtypes.AttributeValueMemberS{Value: model.SKState}, "availability": &ddbtypes.AttributeValueMemberS{Value: "garbage"},
				"generation": &ddbtypes.AttributeValueMemberN{Value: "1"}},
		} {
			t.Run(name, func(t *testing.T) {
				e, h := cdbService(t, "a")
				e.cdbPutRaw(t, item)
				mut, objects := e.lambdaMutationCounts(), e.s3.ObjectCount(rBucket)

				rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))

				if err == nil || rep.ExitCode == ExitOK {
					t.Fatalf("the deploy went on over a corrupt STATE: %+v, %v", rep, err)
				}
				if !equalCounts(e.lambdaMutationCounts(), mut) || e.s3.ObjectCount(rBucket) != objects {
					t.Fatal("a corrupt row made the deploy touch AWS")
				}
				if v := e.aliasVersion(t, "a"); v != "1" {
					t.Fatalf("the alias serves %q, want the old version", v)
				}
			})
		}
	})

	t.Run("OP row deleted: resume, deploy and adopt all refuse and AWS is not touched", func(t *testing.T) {
		e, h, opID := blocked(t)
		e.cdbDelete(t, model.OpSK(opID))
		mut := e.lambdaMutationCounts()
		st := e.state(t)

		rrep, rerr := e.cdbRerun(t, e.execDeps(), h)
		if rerr == nil || !errors.Is(rerr, store.ErrNotFound) || rrep.ExitCode != ExitFailed {
			t.Fatalf("resume = %+v, %v, want it refused: the operation row is gone", rrep, rerr)
		}
		drep, derr := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x2"))
		if !errors.Is(derr, ErrServiceBlocked) || drep.ExitCode != ExitBlocked {
			t.Fatalf("deploy = %+v, %v, want the service still blocked", drep, derr)
		}
		// DIVERGES from Annex A CH-03.7: adopt is not the way out here.
		_, aerr := e.cdbAdopt(t)
		if !errors.Is(aerr, recover.ErrNotAdoptable) {
			t.Fatalf("adopt: %v, want it refused (the operation has no row)", aerr)
		}
		if !equalCounts(e.lambdaMutationCounts(), mut) {
			t.Fatalf("a refusal touched Lambda: %v -> %v", mut, e.lambdaMutationCounts())
		}
		if got := e.state(t); got.Availability != model.AvailabilityBlocked || got.ActiveOperationID != opID || got.Generation != st.Generation {
			t.Fatalf("STATE = %+v, want it as it was: blocked by the operation that lost its row", got)
		}
	})

	t.Run("FUNCTION rows deleted: resume refuses, adopt starts again from AWS", func(t *testing.T) {
		e, h, opID := blocked(t)
		e.cdbDelete(t, model.FunctionSK(opID, "a"))
		mut := e.lambdaMutationCounts()

		rrep, rerr := e.cdbRerun(t, e.execDeps(), h)
		if rerr == nil || rrep.ExitCode != ExitFailed || !errors.As(rerr, new(*recover.ResumeRefusalError)) {
			t.Fatalf("resume = %+v, %v, want it refused: no plan to continue", rrep, rerr)
		}
		if !equalCounts(e.lambdaMutationCounts(), mut) {
			t.Fatalf("the refusal touched Lambda: %v -> %v", mut, e.lambdaMutationCounts())
		}
		// adopt: what AWS has (the new code in $LATEST, the alias on the old version) becomes the baseline.
		ares, aerr := e.cdbAdopt(t)
		if aerr != nil || ares.Generation != 2 {
			t.Fatalf("adopt = %+v, %v", ares, aerr)
		}
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.Generation != 2 {
			t.Fatalf("STATE = %+v, want the service free at generation 2", st)
		}
		if !equalCounts(e.lambdaMutationCounts(), mut) || e.aliasVersion(t, "a") != "1" {
			t.Fatal("adopt changed Lambda")
		}
	})

	t.Run("STEP rows deleted: resume plans again from AWS and finishes", func(t *testing.T) {
		e, h, opID := blocked(t)
		for _, r := range e.steps(t, opID) {
			e.cdbDelete(t, r.SK)
		}

		rrep, rerr := e.cdbRerun(t, e.execDeps(), h)

		if rerr != nil || rrep.Result != "SUCCEEDED" || rrep.OperationID != opID {
			t.Fatalf("resume = %+v, %v", rrep, rerr)
		}
		// AWS ends where the deploy was going: the new version live, whole, and the service free.
		if v := e.aliasVersion(t, "a"); v != "2" {
			t.Fatalf("the alias serves %q, want the new version", v)
		}
		e.cdbNoSplit(t, "a")
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.Generation != 2 || st.ActiveOperationID != "" {
			t.Fatalf("STATE = %+v", st)
		}
		e.cdbRequireClean(t, opID)
	})
}
