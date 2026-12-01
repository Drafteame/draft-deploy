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
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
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
			// The write is sent again with a growing wait, a bounded number of times (the policy of the engine),
			// and then the deploy gives up.
			if hits := rule.hitCount(d); hits != engine.DefaultMaxAttempts {
				t.Fatalf("the reservation was sent %d times, want the %d attempts of the policy", hits, engine.DefaultMaxAttempts)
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
//
// What the failure means depends on what the ledger proves, read consistently after the retries ran out
// (executor.intentNotWritten):
//
//   - the INTENT row is NOT there and no alias moved: the operation closes FAILED (the service AVAILABLE,
//     generation and baseline unchanged, exit 1) and a plain new deploy proceeds;
//   - the INTENT row IS there (the write landed and only its answers were lost): a step open INTENT, so the
//     operation BLOCKS and resume resolves it against AWS;
//   - the ledger cannot be read: nothing is proven, the operation BLOCKS;
//   - the INTENT is of a step after an alias moved: it is not "before the alias", the route is the one of any
//     failure at that point (never FAILED).
//
// The block reason is AWS_ERROR when it blocks: no Lambda call was made for the step, so no result is unknown
// (AWS_RESULT_UNKNOWN would send a person to look for a change that was never sent), and the catalog of block
// reasons has no reason about the table itself.
func TestChaos_CH03_2_intent_write_fails(t *testing.T) {
	want := cdbControl(t, "a")
	earlier := map[string]int{"UpdateFunctionCode": 1, "PublishVersion": 1}
	kinds := []struct {
		name      string
		kind      model.StepKind
		confirmed int            // steps CONFIRMED before the one whose INTENT fails
		applied   map[string]int // Lambda calls the earlier steps made
	}{
		{"first step", model.StepUpdateCode, 0, nil},
		{"the move of the alias", model.StepUpdateAlias, 3, earlier},
	}
	faults := []struct {
		name  string
		fault func(model.StepKind) cdbFault
	}{
		{"timeout", func(model.StepKind) cdbFault { return cdbTimeout }},
		{"503", func(model.StepKind) cdbFault { return cdbUnavailable }},
		{"throttled", func(k model.StepKind) cdbFault {
			if k == model.StepUpdateAlias {
				return cdbThrottleTx // the move of the alias is a transaction
			}
			return cdbThrottle
		}},
	}

	t.Run("the INTENT is not in the ledger: FAILED, the service is free and a new deploy proceeds", func(t *testing.T) {
		for _, k := range kinds {
			for _, f := range faults {
				t.Run(k.name+", "+f.name, func(t *testing.T) {
					e, h := cdbService(t, "a")
					d := newCdbDDB(e)
					base := d.lambdaCount()
					mutBefore := e.lambdaMutationCounts()
					before := e.state(t)
					rule := d.add("intent", cdbStepIntent(k.kind), f.fault(k.kind), 0, 0)
					rec, ctx := telemetrytest.NewRecorder(t)
					dd, _ := e.cdbDeps()

					rep, err := Deploy(ctx, dd, e.execInput(h, "x1"))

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
					if got, wantMut := e.lambdaMutationCounts(), cdbPlus(mutBefore, k.applied); !equalCounts(got, wantMut) {
						t.Fatalf("Lambda mutations = %v, want %v: the step whose INTENT was never written touched AWS", got, wantMut)
					}
					rows := e.steps(t, rep.OperationID)
					if len(rows) != k.confirmed {
						t.Fatalf("ledger = %v, want only the %d earlier steps (no row for the step that could not be recorded)", stepKinds(rows), k.confirmed)
					}
					requireAllConfirmed(t, rows)
					if v := e.aliasVersion(t, "a"); v != "1" {
						t.Fatalf("the alias serves %q: the traffic must not have moved", v)
					}
					// FAILED, not BLOCKED: exit 1, the service AVAILABLE, no lease, the generation and the baseline as they were.
					var failed *OperationFailedError
					if !errors.As(err, &failed) || failed.Reason != model.FailVerifiedNotApplied || errors.Is(err, ErrBlocked) {
						t.Fatalf("err = %v, want the operation FAILED (%s)", err, model.FailVerifiedNotApplied)
					}
					if rep.Result != string(model.OpFailed) || rep.ExitCode != ExitFailed || rep.FailReason != string(model.FailVerifiedNotApplied) || rep.Reason != "" {
						t.Fatalf("report = %+v, want FAILED with exit code %d and no block reason", rep, ExitFailed)
					}
					st, op := e.state(t), e.op(t, rep.OperationID)
					if st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Generation != before.Generation ||
						st.BaselineRef != before.BaselineRef || st.BaselineSHA256 != before.BaselineSHA256 {
						t.Fatalf("STATE = %+v, want the service free with generation %d and the baseline of before (%+v)", st, before.Generation, before)
					}
					if op.Status != model.OpFailed || op.BlockReason != "" || op.FailReason != model.FailVerifiedNotApplied {
						t.Fatalf("OP = %+v, want FAILED", op)
					}
					d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())

					// DynamoDB is back: a plain new deploy proceeds (no resume: the operation is closed).
					d.clear()
					rrep, err := Deploy(t.Context(), dd, e.execInput(h, "x2"))
					if err != nil || rrep.Result != "SUCCEEDED" || rrep.ExitCode != ExitOK || rrep.OperationID == rep.OperationID {
						t.Fatalf("new deploy: %v (%+v)", err, rrep)
					}
					if k.confirmed == 0 {
						// Nothing was applied by the failed one: the new deploy is the control.
						e.cdbFacts(t, rrep.OperationID, "a").requireEqual(t, "new deploy after the failed INTENT", want)
					} else if v := e.aliasVersion(t, "a"); v == "1" {
						t.Fatalf("the alias still serves version 1 after the new deploy")
					}
					e.cdbRequireClean(t, rrep.OperationID)
					d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
				})
			}
		}
	})

	// The INTENT landed and only its answer was lost: the resend finds the row our write left and the store
	// recognizes it as our own (db.own_write). The step is written once and the deploy goes on, like the control.
	t.Run("the INTENT landed and its answer was lost: recognized as our own, the deploy goes on", func(t *testing.T) {
		for _, k := range kinds {
			t.Run(k.name, func(t *testing.T) {
				e, h := cdbService(t, "a")
				d := newCdbDDB(e)
				base := d.lambdaCount()
				rule := d.add("intent", cdbStepIntent(k.kind), cdbLostResponse, 0, 1)
				rec, ctx := telemetrytest.NewRecorder(t)

				rep, err := Deploy(ctx, e.execDeps(), e.execInput(h, "x1"))

				if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rule.hitCount(d) != 1 {
					t.Fatalf("Deploy = %+v, %v (lost answers: %d): the lost answer of an applied INTENT must not stop the deploy", rep, err, rule.hitCount(d))
				}
				e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "lost answer of the INTENT", want)
				e.cdbRequireClean(t, rep.OperationID)
				d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
				own := 0
				for _, sp := range rec.Named(telemetry.SpanStepIntent) {
					if v, ok := sp.Attr("db.own_write"); ok && v.AsBool() {
						own++
					}
				}
				if own != 1 {
					t.Fatalf("INTENT writes recognized as our own = %d, want 1", own)
				}
			})
		}
	})

	// The INTENT landed, its answer was lost and every resend failed too: the ledger HAS the row, so the step is
	// open INTENT. Nothing is FAILED (the INTENT is there): the operation blocks (AWS_ERROR, see above) and resume
	// resolves the step against AWS.
	t.Run("the INTENT is in the ledger but the retries ran out: BLOCKED, never FAILED", func(t *testing.T) {
		for _, k := range kinds {
			t.Run(k.name, func(t *testing.T) {
				e, h := cdbService(t, "a")
				d := newCdbDDB(e)
				base := d.lambdaCount()
				mutBefore := e.lambdaMutationCounts()
				d.add("landed", cdbStepIntent(k.kind), cdbLostResponse, 0, 1)
				rest := d.add("the resends", cdbStepIntent(k.kind), cdbTimeout, 0, 0)
				dd, _ := e.cdbDeps()

				rep, err := Deploy(t.Context(), dd, e.execInput(h, "x1"))

				if hits := rest.hitCount(d); hits != engine.DefaultMaxAttempts-1 {
					t.Fatalf("the resends failed %d times, want %d", hits, engine.DefaultMaxAttempts-1)
				}
				var be *BlockedError
				if !errors.As(err, &be) || errors.As(err, new(*OperationFailedError)) || rep.Result != "BLOCKED" || rep.ExitCode != ExitBlocked || rep.Reason != string(model.BlockAWSError) {
					t.Fatalf("err = %v, report = %+v, want BLOCKED %s (the INTENT is in the ledger: the step is open)", err, rep, model.BlockAWSError)
				}
				if st := e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID != rep.OperationID {
					t.Fatalf("STATE = %+v, want BLOCKED on the operation", st)
				}
				d.clear() // to read the ledger
				rows := e.steps(t, rep.OperationID)
				if len(rows) != k.confirmed+1 || rows[len(rows)-1].Kind != k.kind || rows[len(rows)-1].Status != model.StepIntent {
					t.Fatalf("ledger = %v, want %d confirmed steps and the %s left INTENT", stepKinds(rows), k.confirmed, k.kind)
				}
				// AWS was not touched for it.
				if got, wantMut := e.lambdaMutationCounts(), cdbPlus(mutBefore, k.applied); !equalCounts(got, wantMut) {
					t.Fatalf("Lambda mutations = %v, want %v: the step whose answer was lost touched AWS", got, wantMut)
				}
				d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())

				// Resume reads AWS, sees nothing applied for the step, and finishes like the control.
				rrep, err := e.cdbRerun(t, dd, h)
				if err != nil || rrep.Result != "SUCCEEDED" || rrep.ExitCode != ExitOK || rrep.OperationID != rep.OperationID {
					t.Fatalf("re-run: %v (%+v)", err, rrep)
				}
				// Like the control, plus the step the dead process left INTENT: resume closes it FAILED (AWS has nothing
				// of it) and runs it again as a new step.
				wantRerun := want
				left := fmt.Sprintf("%s %s %s", k.kind, e.names["a"], model.StepFailed)
				at := slices.IndexFunc(want.ledger, func(l string) bool { return strings.HasPrefix(l, string(k.kind)) })
				wantRerun.ledger = slices.Insert(slices.Clone(want.ledger), at, left)
				e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "re-run after the INTENT whose answer was lost", wantRerun)
				d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
			})
		}
	})

	// The INTENT cannot be written and neither can the ledger be read: nothing proves that the INTENT is not there
	// (a timeout does not prove a write did not land), so the operation blocks as it always did.
	t.Run("the ledger cannot be read: BLOCKED", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		base := d.lambdaCount()
		mutBefore := e.lambdaMutationCounts()
		intent := d.add("intent", cdbStepIntent(model.StepUpdateCode), cdbTimeout, 0, 0)
		// From the moment the INTENT ran out of attempts, every read of the ledger (Query) fails. The rule is
		// judged under the lock of d, so it may read the hits of the other one.
		d.add("ledger", func(c cdbCall) bool { return c.op == "Query" && intent.hits >= engine.DefaultMaxAttempts }, cdbUnavailable, 0, 0)

		rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))

		var be *BlockedError
		if !errors.As(err, &be) || errors.As(err, new(*OperationFailedError)) || rep.Result != "BLOCKED" || rep.ExitCode != ExitBlocked || rep.Reason != string(model.BlockAWSError) {
			t.Fatalf("err = %v, report = %+v, want BLOCKED %s", err, rep, model.BlockAWSError)
		}
		if st := e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID != rep.OperationID {
			t.Fatalf("STATE = %+v, want BLOCKED on the operation", st)
		}
		d.clear() // to read the ledger
		if rows := e.steps(t, rep.OperationID); len(rows) != 0 {
			t.Fatalf("ledger = %v, want it empty (the INTENT never landed)", stepKinds(rows))
		}
		if got := e.lambdaMutationCounts(); !equalCounts(got, mutBefore) {
			t.Fatalf("Lambda mutations = %v, want %v", got, mutBefore)
		}
		d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())

		rrep, err := e.cdbRerun(t, e.execDeps(), h)
		if err != nil || rrep.Result != "SUCCEEDED" || rrep.OperationID != rep.OperationID {
			t.Fatalf("re-run: %v (%+v)", err, rrep)
		}
		e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "re-run after the unreadable ledger", want)
	})

	// The close FAILED goes through the same wrapper as every other write: it retries a transient failure with a backoff,
	// recognizes its own lost answer, and when it runs out of attempts the operation BLOCKS (AWS_ERROR). Two routes end in it: the
	// INTENT that never landed and a definite rejection before the alias moved (a permission).
	failClose := func(c cdbCall) bool {
		return c.anyWrite(func(w cdbWrite) bool {
			return w.kind == "update" && strings.HasPrefix(w.sk, "OP#") && !strings.Contains(w.sk[len("OP#"):], "#") && w.has(string(model.OpFailed))
		})
	}
	routes := map[string]func(t *testing.T, e *env, d *cdbDDB){
		"the INTENT never landed": func(t *testing.T, e *env, d *cdbDDB) {
			d.add("intent", cdbStepIntent(model.StepUpdateCode), cdbTimeout, 0, 0)
		},
		"a permission rejected before the alias moved": func(t *testing.T, e *env, d *cdbDDB) {
			e.lam.RejectNext("PublishVersion", deniedErr("PublishVersion"))
		},
	}
	t.Run("the close FAILED retries, recognizes its own write and blocks when it runs out", func(t *testing.T) {
		for route, arm := range routes {
			t.Run(route+", transient", func(t *testing.T) {
				e, h := cdbService(t, "a")
				d := newCdbDDB(e)
				arm(t, e, d)
				rule := d.add("close", failClose, cdbThrottleTx, 0, engine.DefaultMaxAttempts-1)
				rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
				var failed *OperationFailedError
				if !errors.As(err, &failed) || rep.Result != string(model.OpFailed) || rep.ExitCode != ExitFailed || rule.hitCount(d) != engine.DefaultMaxAttempts-1 {
					t.Fatalf("report = %+v, err = %v (failed closes: %d), want FAILED after the retries", rep, err, rule.hitCount(d))
				}
				if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" {
					t.Fatalf("STATE = %+v, want the service free", st)
				}
			})
			t.Run(route+", own write", func(t *testing.T) {
				e, h := cdbService(t, "a")
				d := newCdbDDB(e)
				arm(t, e, d)
				rule := d.add("close", failClose, cdbLostResponse, 0, 1)
				rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
				var failed *OperationFailedError
				if !errors.As(err, &failed) || rep.Result != string(model.OpFailed) || rule.hitCount(d) != 1 {
					t.Fatalf("report = %+v, err = %v (lost answers: %d), want FAILED, recognized as our own write", rep, err, rule.hitCount(d))
				}
				if op := e.op(t, rep.OperationID); op.Status != model.OpFailed || op.BlockReason != "" {
					t.Fatalf("OP = %+v, want FAILED and not blocked", op)
				}
				if st := e.state(t); st.Availability != model.AvailabilityAvailable {
					t.Fatalf("STATE = %+v", st)
				}
			})
			t.Run(route+", retries exhausted", func(t *testing.T) {
				e, h := cdbService(t, "a")
				d := newCdbDDB(e)
				arm(t, e, d)
				rule := d.add("close", failClose, cdbTimeout, 0, 0)
				rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
				if hits := rule.hitCount(d); hits != engine.DefaultMaxAttempts {
					t.Fatalf("close attempts = %d, want %d", hits, engine.DefaultMaxAttempts)
				}
				if err == nil || errors.As(err, new(*OperationFailedError)) || rep.Result != "BLOCKED" || rep.Reason != string(model.BlockAWSError) {
					t.Fatalf("report = %+v, err = %v, want BLOCKED %s", rep, err, model.BlockAWSError)
				}
			})
		}
	})

	// The last attempt of the INTENT timed out and its write lands LATE, after the ledger was read and before the close: the
	// close checks that the STEP row is still absent, so it fails and the operation BLOCKS instead of ending FAILED with an
	// orphan INTENT row.
	t.Run("an INTENT that lands late: the close FAILED is refused and the operation blocks", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		intent := d.add("intent", cdbStepIntent(model.StepUpdateCode), cdbTimeout, 0, 0)
		done := false
		// The read of the OP right before the close: the late INTENT lands now (judged under the lock of d).
		d.add("late", func(c cdbCall) bool {
			if c.op != "GetItem" || done || intent.hits < engine.DefaultMaxAttempts {
				return false
			}
			done = true
			st, err := e.ddb.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(rTable), ConsistentRead: aws.Bool(true),
				Key: map[string]ddbtypes.AttributeValue{"PK": &ddbtypes.AttributeValueMemberS{Value: rPK}, "SK": &ddbtypes.AttributeValueMemberS{Value: model.SKState}}})
			if err != nil {
				t.Error(err)
				return false
			}
			opID := cdbS(st.Item["activeOperationId"])
			_, err = e.ddb.PutItem(t.Context(), &dynamodb.PutItemInput{TableName: aws.String(rTable), Item: map[string]ddbtypes.AttributeValue{
				"PK": &ddbtypes.AttributeValueMemberS{Value: rPK}, "SK": &ddbtypes.AttributeValueMemberS{Value: model.StepSK(opID, 1)},
				"kind": &ddbtypes.AttributeValueMemberS{Value: string(model.StepUpdateCode)}, "status": &ddbtypes.AttributeValueMemberS{Value: string(model.StepIntent)}}})
			if err != nil {
				t.Error(err)
			}
			return false
		}, cdbTimeout, 0, 0)

		rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))

		if !done || err == nil || errors.As(err, new(*OperationFailedError)) || rep.Result != "BLOCKED" || rep.Reason != string(model.BlockAWSError) {
			t.Fatalf("late = %v, report = %+v, err = %v, want BLOCKED %s (no FAILED op with an orphan INTENT)", done, rep, err, model.BlockAWSError)
		}
		if op := e.op(t, rep.OperationID); op.Status == model.OpFailed {
			t.Fatalf("OP = %+v", op)
		}
	})

	// The INTENT of a step AFTER the alias moved: not "before the alias". The route is the one of every failure
	// at that point (the alias is restored, the validation of the restoration gets through, the operation closes
	// ROLLED_BACK), never FAILED: that would report "no traffic changed" with the traffic on the new version.
	t.Run("the INTENT of a step after the alias moved: not FAILED", func(t *testing.T) {
		e, h := cdbService(t, "a")
		d := newCdbDDB(e)
		// Only the first round of attempts fails: the validation that follows the restoration gets through.
		d.add("intent", cdbStepIntent(model.StepValidateService), cdbTimeout, 0, engine.DefaultMaxAttempts)
		dd, _ := e.cdbDeps()

		rep, err := Deploy(t.Context(), dd, e.execInput(h, "x1"))

		if err == nil || errors.As(err, new(*OperationFailedError)) || rep.Result == string(model.OpFailed) {
			t.Fatalf("err = %v, report = %+v: an INTENT after the alias moved must not close FAILED", err, rep)
		}
		var rb *RolledBackError
		if !errors.As(err, &rb) || rep.Result != string(model.OpRolledBack) || rep.ExitCode != ExitNotDeployed {
			t.Fatalf("err = %v, report = %+v, want ROLLED_BACK (exit %d)", err, rep, ExitNotDeployed)
		}
		if v := e.aliasVersion(t, "a"); v != "1" {
			t.Fatalf("the alias serves %q, want the previous version 1 (restored)", v)
		}
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.Generation != 2 {
			t.Fatalf("STATE = %+v, want the service free at generation 2", st)
		}
	})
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
// The block reason is AWS_RESULT_UNKNOWN for every form of the failure (timeout, 503 or throttling): a Lambda call
// was made for the step and the ledger does not say how it ended (blockReasonOf, engine.WriteError).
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
		{"UPDATE_ALIAS, throttled", model.StepUpdateAlias, cdbThrottle, model.BlockAWSResultUnknown, map[string]int{"UpdateFunctionCode": 1, "PublishVersion": 1, "UpdateAlias": 1}},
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
			_, gerr := s.Kit.Engine.Run(t.Context(), engine.Spec{Kind: model.StepPreflight, Function: last.Function, Desired: "{}", // same lane as the open step: the gate is per lane

				Call: func(context.Context) (string, error) { called = true; return "", nil }})
			var pc *engine.PreviousNotConfirmedError
			if !errors.As(gerr, &pc) || called || pc.Seq != int64(len(rows)) || pc.Status != model.StepIntent {
				t.Fatalf("next step: %v (called=%v), want PreviousNotConfirmedError on step %d", gerr, called, len(rows))
			}
			// BLOCKED, naming the step, with the same reason whatever the form of the failure (see above).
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

// CH-03.5: DynamoDB throttles writes. Every conditional write is retried with a growing wait (the engine's policy,
// a bounded number of attempts) and the deploy goes on: it ends like the control, no AWS call is repeated. The ledger
// writes are retried by the engine and the retries are visible in the step span (step.retry.count,
// step.retry.backoff_ms); the others (reservation, FUNCTION rows, alias baselines, OP phase, close) by one wrapper
// (retryWrite) with the same policy. A DynamoDB throttle is not an AWS throttle: it does not count in
// step.throttled.count.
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
		// The renewal is retried a few seconds later: after three throttled ones it gets through. The test moves
		// the virtual clock a second at a time, which is what makes the renewer wake up.
		for i := 0; rule.hitCount(d) < 3; i++ {
			if i >= 600 {
				t.Fatalf("the renewal was throttled %d times, want 3", rule.hitCount(d))
			}
			e.clk.Advance(time.Second)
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

	// The writes that are not a ledger step (the reservation, the FUNCTION rows, the alias baselines and the OP
	// phase before the first move, the close) go through ONE wrapper (retryWrite) with the same policy as the
	// ledger: a transient failure (throttling, a conflict, a timeout, a 503) is sent again with a growing wait, a
	// bounded number of times. A write that landed and whose answer was lost is recognized as our own on the resend.
	writes := []struct {
		name  string
		match func(cdbCall) bool
	}{
		{"reservation", cdbReservation},
		{"FUNCTION rows", cdbFunctionRows},
		{"alias baseline before the first move", cdbBaselineRows},
		{"operation phase before the first move", cdbOpWrite},
		{"close", cdbClose},
	}

	t.Run("the other writes retry a transient failure and the deploy ends like the control", func(t *testing.T) {
		for _, w := range writes {
			for name, fault := range map[string]cdbFault{"throttled": cdbThrottle, "canceled transaction with ThrottlingError": cdbThrottleTx, "timeout": cdbTimeout, "503": cdbUnavailable} {
				t.Run(w.name+", "+name, func(t *testing.T) {
					e, h := cdbService(t, "a")
					d := newCdbDDB(e)
					base := d.lambdaCount()
					rule := d.add("transient", w.match, fault, 0, engine.DefaultMaxAttempts-1) // gets through on the last attempt
					rec, ctx := telemetrytest.NewRecorder(t)

					rep, err := Deploy(ctx, e.execDeps(), e.execInput(h, "x1"))

					if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rule.hitCount(d) != engine.DefaultMaxAttempts-1 {
						t.Fatalf("Deploy = %+v, %v (failed writes: %d): a transient failure must be transparent", rep, err, rule.hitCount(d))
					}
					e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "transient failure of the "+w.name, want)
					e.cdbRequireClean(t, rep.OperationID)
					d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
					// The waits grow, like the ones of the ledger.
					var waits []int64
					for _, sp := range rec.Spans() {
						for _, ev := range sp.EventsNamed(telemetry.EventRetry) {
							waits = append(waits, ev.Attrs["backoff_ms"].AsInt64())
						}
					}
					if len(waits) != engine.DefaultMaxAttempts-1 {
						t.Fatalf("retry events = %v, want %d", waits, engine.DefaultMaxAttempts-1)
					}
					for i, ms := range waits {
						if ms <= 0 || (i > 0 && ms < waits[i-1]) {
							t.Fatalf("waits between attempts = %v ms: want them to grow", waits)
						}
					}
				})
			}
		}
	})

	t.Run("the other writes: the answer of a write that landed is lost, it is recognized and nothing is repeated", func(t *testing.T) {
		ctl, ch := cdbService(t, "a")
		if rep, err := Deploy(t.Context(), ctl.execDeps(), ctl.execInput(ch, "control")); err != nil || rep.ExitCode != ExitOK {
			t.Fatalf("control: %v (%+v)", err, rep)
		}
		wantRows := ctl.ddb.Len()
		for _, w := range writes {
			t.Run(w.name, func(t *testing.T) {
				e, h := cdbService(t, "a")
				d := newCdbDDB(e)
				base := d.lambdaCount()
				rule := d.add("lost", w.match, cdbLostResponse, 0, 1)

				rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))

				if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rule.hitCount(d) != 1 {
					t.Fatalf("Deploy = %+v, %v (lost answers: %d): the lost answer of an applied write must not stop the deploy", rep, err, rule.hitCount(d))
				}
				// No duplicate: the same facts and the same rows as the control, and no block.
				e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "lost answer of the "+w.name, want)
				if got := e.ddb.Len(); got != wantRows {
					t.Fatalf("rows = %d, the control left %d: a write was applied twice", got, wantRows)
				}
				if op := e.op(t, rep.OperationID); op.Status != model.OpSucceeded || op.BlockReason != "" {
					t.Fatalf("OP = %+v, want SUCCEEDED with no block", op)
				}
				e.cdbRequireClean(t, rep.OperationID)
				d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
			})
		}
	})

	// When the retries run out the outcome is the one of a write that failed: the reservation leaves the service
	// untouched (FAILED, exit 1); the others BLOCK, with reason AWS_ERROR for every form of the failure (no Lambda
	// call is pending, so no result is unknown), and `resume` finishes without repeating a call. The exception is
	// the FUNCTION rows: `resume` refuses an operation that never completed its plan and the way out is `adopt`.
	t.Run("the other writes: the retries run out", func(t *testing.T) {
		for _, w := range writes {
			for name, fault := range map[string]cdbFault{"throttled": cdbThrottleTx, "timeout": cdbTimeout} {
				t.Run(w.name+", "+name, func(t *testing.T) {
					e, h := cdbService(t, "a")
					d := newCdbDDB(e)
					before := e.cdbTake(t)
					base := d.lambdaCount()
					rule := d.add("always", w.match, fault, 0, 0)

					rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))

					if hits := rule.hitCount(d); hits != engine.DefaultMaxAttempts || err == nil {
						t.Fatalf("hits = %d, err = %v, want %d attempts and a failed deploy", hits, err, engine.DefaultMaxAttempts)
					}
					if !errors.Is(err, engine.ErrWriteRetriesExhausted) {
						t.Fatalf("err = %v, want the retries exhausted", err)
					}
					d.clear()
					if w.name == "reservation" {
						if rep.Result != "FAILED" || rep.ExitCode != ExitFailed || rep.OperationID != "" {
							t.Fatalf("report = %+v, want FAILED (exit %d) with no operation", rep, ExitFailed)
						}
						before.requireSame(t, "the reservation that ran out of retries", e.cdbTake(t))
						return
					}
					if rep.Result != "BLOCKED" || rep.Reason != string(model.BlockAWSError) || rep.ExitCode != ExitBlocked {
						t.Fatalf("report = %+v, want BLOCKED %s", rep, model.BlockAWSError)
					}
					if w.name != "close" && !equalCounts(e.lambdaMutationCounts(), before.mutations) {
						t.Fatalf("Lambda was mutated before the write that ran out of retries: %v -> %v", before.mutations, e.lambdaMutationCounts())
					}
					d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
					if w.name == "FUNCTION rows" {
						e.cdbRequireNeedsAdopt(t, h)
						return
					}
					// The way out is the same as for any block: resume. It finishes without repeating a call.
					rrep, err := e.cdbRerun(t, e.execDeps(), h)
					if err != nil || rrep.Result != "SUCCEEDED" || rrep.ExitCode != ExitOK {
						t.Fatalf("resume: %v (%+v)", err, rrep)
					}
					e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "resume after the write that ran out of retries", want)
					e.cdbRequireClean(t, rep.OperationID)
				})
			}
		}
	})

	// A resumed operation writes through the same wrapper: the unblock of the operation and its close retry too.
	t.Run("resume: its own writes retry a transient failure", func(t *testing.T) {
		unblock := func(c cdbCall) bool {
			return c.anyWrite(func(w cdbWrite) bool {
				return w.kind == "update" && strings.HasPrefix(w.sk, "OP#") && !strings.Contains(w.sk[len("OP#"):], "#") && w.has(string(model.OpRunning))
			}) && c.anyWrite(func(w cdbWrite) bool { return w.kind == "update" && w.sk == model.SKState }) && !cdbClose(c)
		}
		for name, match := range map[string]func(cdbCall) bool{"unblock": unblock, "close": cdbClose} {
			t.Run(name, func(t *testing.T) {
				e, h := cdbService(t, "a")
				d := newCdbDDB(e)
				base := d.lambdaCount()
				d.add("block the operation", cdbBaselineRows, cdbTimeout, 0, 0)
				rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
				if err == nil || rep.Result != "BLOCKED" {
					t.Fatalf("Deploy = %+v, %v, want BLOCKED", rep, err)
				}
				d.clear()
				rule := d.add("transient", match, cdbThrottleTx, 0, engine.DefaultMaxAttempts-1)

				rrep, err := e.cdbRerun(t, e.execDeps(), h)

				if err != nil || rrep.Result != "SUCCEEDED" || rrep.OperationID != rep.OperationID || rule.hitCount(d) != engine.DefaultMaxAttempts-1 {
					t.Fatalf("resume = %+v, %v (failed writes: %d), want it to go through after the retries", rrep, err, rule.hitCount(d))
				}
				e.cdbFacts(t, rep.OperationID, "a").requireEqual(t, "resume with a throttled "+name, want)
				d.cdbRequireLedgerBeforeAWS(t, base, d.lambdaCount())
			})
		}
	})
}

// cdbRequireNeedsAdopt checks the way out of an operation that stopped before its plan was complete (the FUNCTION
// rows could not be written): `resume` refuses it, a plain deploy finds the service blocked, and `adopt` frees it
// as a new generation, so the package of generation 1 is stale.
func (e *env) cdbRequireNeedsAdopt(t *testing.T, hash string) {
	t.Helper()
	rrep, rerr := e.cdbRerun(t, e.execDeps(), hash)
	var refusal *recover.ResumeRefusalError
	if rerr == nil || !errors.As(rerr, &refusal) || rrep.ExitCode != ExitFailed {
		t.Fatalf("resume = %+v, %v, want it refused (the operation never completed its plan)", rrep, rerr)
	}
	drep, derr := Deploy(t.Context(), e.execDeps(), e.execInput(hash, "x2"))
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
	srep, serr := Deploy(t.Context(), e.execDeps(), e.execInput(hash, "x3"))
	var stale *planner.StalePackageError
	if !errors.As(serr, &stale) || srep.ExitCode != ExitFailed {
		t.Fatalf("deploy of the same package after adopt = %+v, %v, want the stale package (it was prepared for generation 1)", srep, serr)
	}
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
		// The next renewal (a virtual minute away) is refused by the fence.
		for i := 0; s.Ctx.Err() == nil; i++ {
			if i >= 300 {
				t.Fatal("the work of the old process was never stopped")
			}
			e.clk.Advance(time.Second)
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
