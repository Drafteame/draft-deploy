package store

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// The model now carries Revision on STEP and FUNCTION rows: it is decoded on
// read and is the natural `expected` of UpdateRow.
func TestStepAndFunctionRevisionIsDecodedAndUsedAsExpected(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	ctx := t.Context()

	stepKey := model.Key{PK: testPK, SK: model.StepSK("op-X", 1)}
	mustDo(t, s, Create(testStep("op-X", 1, model.StepIntent)))
	st, err := s.GetStep(ctx, testPK, "op-X", 1)
	if err != nil || st.Revision != 0 {
		t.Fatalf("new step = %+v, %v; want revision 0", st, err)
	}
	mustDo(t, s, UpdateRow(stepKey, st.Revision, []Change{Set("status", model.StepUnknown)}))
	st, _ = s.GetStep(ctx, testPK, "op-X", 1)
	if st.Revision != 1 {
		t.Fatalf("revision = %d, want 1", st.Revision)
	}
	mustDo(t, s, UpdateRow(stepKey, st.Revision, []Change{Set("status", model.StepConfirmed)}))
	steps, err := s.ListSteps(ctx, testPK, "op-X")
	if err != nil || len(steps) != 1 || steps[0].Revision != 2 || steps[0].Status != model.StepConfirmed {
		t.Fatalf("ListSteps = %+v, %v; want revision 2", steps, err)
	}

	fnKey := model.Key{PK: testPK, SK: model.FunctionSK("op-X", "api")}
	mustDo(t, s, Create(model.FunctionRow{Key: fnKey, Classification: model.ClassNoop}))
	fn, err := s.GetFunction(ctx, testPK, "op-X", "api")
	if err != nil || fn.Revision != 0 {
		t.Fatalf("new function = %+v, %v", fn, err)
	}
	mustDo(t, s, UpdateRow(fnKey, fn.Revision, []Change{Set("classification", model.ClassCodeOnly)}))
	fn, _ = s.GetFunction(ctx, testPK, "op-X", "api")
	if fn.Revision != 1 {
		t.Fatalf("function revision = %d, want 1", fn.Revision)
	}
	mustDo(t, s, UpdateRow(fnKey, fn.Revision, []Change{Set("classification", model.ClassCodeAndConfig)}))
	fns, _ := s.ListFunctions(ctx, testPK, "op-X")
	if len(fns) != 1 || fns[0].Revision != 2 {
		t.Fatalf("ListFunctions = %+v, want revision 2", fns)
	}
}

// Two writers on one revision that only Incr (or only Remove) would both look
// like own writes and an increment would vanish: UpdateRow refuses them.
func TestUpdateRowNeedsASetAndRefusesIncr(t *testing.T) {
	t.Parallel()
	s, _, g := newTestStore(t)
	key := opKey("op-X")
	for name, w := range map[string]Write{
		"only Incr":         UpdateRow(key, 1, []Change{Incr("blockedStep", 1)}),
		"Incr with Set":     UpdateRow(key, 1, []Change{Set("status", model.OpRunning), Incr("blockedStep", 1)}),
		"only Remove":       UpdateRow(key, 1, []Change{Remove("phase")}),
		"Remove and Remove": UpdateRow(key, 1, []Change{Remove("phase"), Remove("blockReason")}),
		"state: delta 0":    UpdateState(testPK, Fence{}, []Change{Incr("generation", 0)}),
		"state: delta < 0":  UpdateState(testPK, Fence{}, []Change{Incr("generation", -1)}),
		"state: no epoch":   UpdateState(testPK, Fence{Owner: "a", Epoch: 1}, []Change{Remove("leaseEpoch")}),
	} {
		if err := s.Do(t.Context(), w); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", name, err)
		}
	}
	if g.Calls() != 0 {
		t.Fatalf("%d call(s) reached DynamoDB", g.Calls())
	}
	// Set plus Remove is fine, and a counter written with Set has no lost update.
	mustDo(t, s, Create(testOp("op-X", 1, model.OpBlocked)))
	mustDo(t, s, UpdateRow(key, 1, []Change{Set("blockedStep", int64(3)), Remove("phase")}))
	if err := s.Do(t.Context(), UpdateRow(key, 1, []Change{Set("blockedStep", int64(4))})); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("second writer on revision 1 = %v, want ErrConditionFailed", err)
	}
}

func blockTxn(opRev int64) []Write {
	return []Write{
		UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4},
			[]Change{Set("availability", model.AvailabilityBlocked)}, Eq("availability", model.AvailabilityBusy)),
		UpdateRow(opKey("op-X"), opRev, []Change{Set("status", model.OpBlocked), Set("blockReason", model.BlockAWSResultUnknown)}),
	}
}

func seedBusy(t *testing.T, s *Store) {
	t.Helper()
	mustDo(t, s, Create(testState("exec-1", 4)))
	mustDo(t, s, Create(testOp("op-X", 1, model.OpRunning)))
}

// A block keeps the lease identity and has a non-idempotent condition
// (availability is BUSY): the replay of an applied block is still ours.
func TestReplayOfABlockWithoutIdentityChangeIsOurs(t *testing.T) {
	t.Parallel()
	for _, sdkRetry := range []bool{false, true} {
		s, lost := newLostStore(t, sdkRetry)
		seedBusy(t, s)
		lost.arm()
		err := s.Transact(t.Context(), blockTxn(1)...)
		if !sdkRetry {
			assertAmbiguous(t, err)
			err = s.Transact(t.Context(), blockTxn(1)...)
		}
		if err != nil {
			t.Fatalf("sdkRetry=%v: replay = %v, want nil", sdkRetry, err)
		}
		if st := mustGetState(t, s); st.Availability != model.AvailabilityBlocked {
			t.Fatalf("state = %+v", st)
		}
		if op := mustGetOp(t, s, "op-X"); op.Status != model.OpBlocked || op.Revision != 2 {
			t.Fatalf("op = %+v", op)
		}
	}
}

// A close that keeps the lease (generation +1 written with Set, condition on the
// old generation) is also recognised on replay.
func TestReplayOfACloseWithoutReleasingTheLeaseIsOurs(t *testing.T) {
	t.Parallel()
	s, lost := newLostStore(t, false)
	seedBusy(t, s)
	txn := []Write{
		UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4},
			[]Change{Set("generation", int64(13)), Set("availability", model.AvailabilityAvailable)}, Eq("generation", int64(12))),
		UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpSucceeded), Set("closedGeneration", int64(13))}),
	}
	lost.arm()
	assertAmbiguous(t, s.Transact(t.Context(), txn...))
	if err := s.Transact(t.Context(), txn...); err != nil {
		t.Fatalf("replay = %v, want nil", err)
	}
	if st := mustGetState(t, s); st.Generation != 13 {
		t.Fatalf("generation = %d, want 13 (once)", st.Generation)
	}
}

// Another writer applied the same OP change; our STATE change never applied. The
// transaction is canceled and must not be reported as ours.
func TestPartlyForeignTransactionIsNotOurs(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	seedBusy(t, s)
	mustDo(t, s, blockTxn(1)[1]) // the other writer's identical OP change
	err := s.Transact(t.Context(), blockTxn(1)...)
	if !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if st := mustGetState(t, s); st.Availability != model.AvailabilityBusy {
		t.Fatalf("state = %+v, must be untouched", st)
	}
}

// Mutation guards for the transactional own-write criterion.
func TestTransactReplayCriterion(t *testing.T) {
	t.Parallel()
	acquire := func() Write {
		return UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", int64(4))})
	}
	free := model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, LeaseEpoch: 3}

	t.Run("a foreign row next to our own is not ours", func(t *testing.T) {
		t.Parallel()
		s, lost := newLostStore(t, false)
		mustDo(t, s, Create(free))
		txn := []Write{acquire(), Create(testOp("op-X", 1, model.OpPending))}
		lost.arm()
		assertAmbiguous(t, s.Transact(t.Context(), txn...))
		// Someone replaced op-X with a different row; STATE is still ours.
		mustDo(t, s, UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpBlocked), Set("baseGeneration", int64(9))}))
		if err := s.Transact(t.Context(), txn...); !errors.Is(err, ErrTransactionCanceled) {
			t.Fatalf("err = %v, want ErrTransactionCanceled", err)
		}
	})
	t.Run("a failed Check cancels the replay", func(t *testing.T) {
		t.Parallel()
		s, lost := newLostStore(t, false)
		mustDo(t, s, Create(free))
		mustDo(t, s, Create(testOp("op-Z", 1, model.OpPending)))
		txn := []Write{
			Check(opKey("op-Z"), Eq("status", model.OpPending)),
			acquire(),
			Create(testOp("op-X", 1, model.OpPending)),
		}
		lost.arm()
		assertAmbiguous(t, s.Transact(t.Context(), txn...))
		mustDo(t, s, UpdateRow(opKey("op-Z"), 1, []Change{Set("status", model.OpRunning)}))
		if err := s.Transact(t.Context(), txn...); !errors.Is(err, ErrTransactionCanceled) {
			t.Fatalf("err = %v, want ErrTransactionCanceled (the check no longer holds)", err)
		}
	})
	t.Run("a passing Check does not stop the replay", func(t *testing.T) {
		t.Parallel()
		s, lost := newLostStore(t, false)
		mustDo(t, s, Create(free))
		mustDo(t, s, Create(testOp("op-Z", 1, model.OpPending)))
		txn := []Write{Check(opKey("op-Z"), Eq("status", model.OpPending)), acquire(), Create(testOp("op-X", 1, model.OpPending))}
		lost.arm()
		assertAmbiguous(t, s.Transact(t.Context(), txn...))
		if err := s.Transact(t.Context(), txn...); err != nil {
			t.Fatalf("replay = %v, want nil", err)
		}
	})
	t.Run("only checks and a write that cannot be recognised", func(t *testing.T) {
		t.Parallel()
		s, _, _ := newTestStore(t)
		mustDo(t, s, Create(testState("exec-1", 4)))
		mustDo(t, s, Create(testOp("op-Z", 1, model.OpPending)))
		// The renewal has no Set to compare (Incr only) and the check fails.
		err := s.Transact(t.Context(),
			UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4}, []Change{Remove("activeOperationId")}),
			Check(opKey("op-Z"), Eq("status", model.OpRunning)))
		if !errors.Is(err, ErrTransactionCanceled) {
			t.Fatalf("err = %v, want ErrTransactionCanceled", err)
		}
	})
}

// Same owner, other epoch: not our write.
func TestStateOwnWriteNeedsTheEpochToo(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityBusy, LeaseOwner: "exec-2", LeaseEpoch: 5}))
	// Our acquire wanted exec-2 at epoch 4 from fence (none, 3); the row says exec-2 at epoch 5.
	w := UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", int64(4))})
	if err := s.Do(t.Context(), w); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err = %v, want ErrConditionFailed", err)
	}
}

// Same revision-after number and values, but a different revision history: the
// revision check must be part of the criterion on its own.
func TestRowOwnWriteNeedsTheRevisionToo(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(testOp("op-X", 1, model.OpRunning)))
	// expected 5 -> would set revision 6; the row is at revision 1 with the same value.
	err := s.Do(t.Context(), UpdateRow(opKey("op-X"), 5, []Change{Set("status", model.OpRunning)}))
	if !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err = %v, want ErrConditionFailed", err)
	}
}

// A state write that keeps the lease identity and sets nothing cannot be
// recognised, so a failed condition is never reported as ours.
func TestStateWriteWithoutSetIsNeverOwn(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(testState("exec-1", 4)))
	err := s.Do(t.Context(), UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4}, []Change{Remove("activeOperationId")}, Eq("generation", int64(99))))
	if !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err = %v, want ErrConditionFailed", err)
	}
}

// txnStubDB answers every transaction with the given cancellation reasons.
type txnStubDB struct {
	failingDB
	reasons []types.CancellationReason
}

func (d txnStubDB) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return nil, &types.TransactionCanceledException{Message: aws.String("canceled"), CancellationReasons: d.reasons}
}

// A retryable reason next to a failed condition is not a verdict: it comes back
// as a transient, untyped error.
func TestMixedCancellationReasonsAreTransient(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"TransactionConflict", "ThrottlingError", "ProvisionedThroughputExceeded", "ValidationError", "ItemCollectionSizeLimitExceeded"} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			s, err := New(txnStubDB{reasons: []types.CancellationReason{
				{Code: aws.String("ConditionalCheckFailed"), Item: nil},
				{Code: aws.String(code)},
			}}, testTable)
			if err != nil {
				t.Fatal(err)
			}
			err = s.Transact(t.Context(), Create(testOp("a", 1, model.OpPending)), Create(testOp("b", 1, model.OpPending)))
			if err == nil {
				t.Fatal("want an error")
			}
			for _, typed := range []error{ErrTransactionCanceled, ErrConditionFailed, ErrNotFound, ErrInvalidInput} {
				if errors.Is(err, typed) {
					t.Fatalf("err typed as %v: %v", typed, err)
				}
			}
			var tce *types.TransactionCanceledException
			if !errors.As(err, &tce) {
				t.Fatalf("err %v does not wrap the DynamoDB error", err)
			}
		})
	}
	t.Run("all None and no condition", func(t *testing.T) {
		t.Parallel()
		s, _ := New(txnStubDB{reasons: []types.CancellationReason{{Code: aws.String("None")}}}, testTable)
		err := s.Transact(t.Context(), Create(testOp("a", 1, model.OpPending)))
		if err == nil || errors.Is(err, ErrTransactionCanceled) {
			t.Fatalf("err = %v, want a transient error", err)
		}
	})
}

// Probe C: a STATE write that keeps the lease identity with an Incr cannot be
// verified on replay (only Sets are compared), so a transaction where someone
// else applied the same OP change would be reported as ours while generation
// never moved. The write is refused; counters use Set and the computed value.
func TestIncrIsRefusedWhenTheLeaseIdentityIsKept(t *testing.T) {
	t.Parallel()
	s, _, g := newTestStore(t)
	seedBusy(t, s)
	opChange := UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpSucceeded)})
	mustDo(t, s, opChange) // the other writer's identical OP change
	calls := g.Calls()
	err := s.Transact(t.Context(),
		UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4},
			[]Change{Set("availability", model.AvailabilityBusy), Incr("generation", 1)}),
		opChange)
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v, want ErrInvalidInput", err)
	}
	if g.Calls() != calls {
		t.Fatal("the refused write reached DynamoDB")
	}
	if st := mustGetState(t, s); st.Generation != 12 {
		t.Fatalf("generation = %d, want 12", st.Generation)
	}
	// With a changed identity the fence is exclusive and Incr stays allowed.
	mustDo(t, s, UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4},
		[]Change{Set("leaseOwner", "exec-2"), Incr("leaseEpoch", 1), Incr("generation", 1)}))
	if st := mustGetState(t, s); st.LeaseEpoch != 5 || st.Generation != 13 {
		t.Fatalf("state = %+v", st)
	}
}

func closeState(baseline string, gen int64) Write {
	return UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4}, []Change{
		Remove("leaseOwner"), Set("availability", model.AvailabilityAvailable),
		Set("generation", gen), Set("baselineRef", baseline),
	})
}

// Probe C: a release/close leaves owner empty and keeps the epoch, an identity
// that names nobody. Another closer with the same fence got in first with other
// values: the retry must not be reported as ours.
func TestCloseByAnotherWriterWithTheSameFenceIsNotOurs(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	seedBusy(t, s)
	mustDo(t, s, closeState("other-sha", 13))
	if err := s.Do(t.Context(), closeState("our-sha", 13)); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err = %v, want ErrConditionFailed", err)
	}
	if st := mustGetState(t, s); st.BaselineRef != "other-sha" {
		t.Fatalf("state = %+v", st)
	}
}

// Probe D2: STATE was released without closing (generation unchanged) and the OP
// was closed by someone else with identical values: our close transaction is not ours.
func TestReleaseWithoutCloseIsNotOurCloseTransaction(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	seedBusy(t, s)
	mustDo(t, s, UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4},
		[]Change{Remove("leaseOwner"), Set("availability", model.AvailabilityAvailable)}))
	opClose := UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpSucceeded)})
	mustDo(t, s, opClose)
	err := s.Transact(t.Context(), closeState("our-sha", 13), opClose)
	if !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if st := mustGetState(t, s); st.Generation != 12 {
		t.Fatalf("generation = %d, want 12", st.Generation)
	}
}

// Acquire, takeover, release and close still recognise their own write after a
// lost response (the Write is the same on retry, so leaseExpiresAt is the same).
func TestIdentityChangingStateWritesAreOwnAfterALostResponse(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		seed  model.State
		write Write
	}{
		"acquire": {
			model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, LeaseEpoch: 3},
			UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-2"), Incr("leaseEpoch", 1), Set("leaseExpiresAt", int64(999)), Set("leaseRunId", "4821/1")}),
		},
		"takeover": {
			testState("exec-1", 4),
			UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4}, []Change{Set("leaseOwner", "exec-2"), Incr("leaseEpoch", 1), Set("leaseExpiresAt", int64(999))}),
		},
		"release": {
			testState("exec-1", 4),
			UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4}, []Change{Remove("leaseOwner"), Remove("leaseExpiresAt"), Set("availability", model.AvailabilityAvailable)}),
		},
		"close": {testState("exec-1", 4), closeState("sha", 13)},
	}
	for name, tc := range cases {
		for _, sdkRetry := range []bool{false, true} {
			s, lost := newLostStore(t, sdkRetry)
			mustDo(t, s, Create(tc.seed))
			lost.arm()
			err := s.Do(t.Context(), tc.write)
			if !sdkRetry {
				assertAmbiguous(t, err)
				err = s.Do(t.Context(), tc.write)
			}
			if err != nil {
				t.Fatalf("%s (sdkRetry=%v): %v, want nil", name, sdkRetry, err)
			}
		}
	}
}
