package store

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func opKey(id string) model.Key { return model.Key{PK: testPK, SK: model.OpSK(id)} }

func mustGetOp(t *testing.T, s *Store, id string) model.Op {
	t.Helper()
	op, err := s.GetOp(t.Context(), testPK, id)
	if err != nil {
		t.Fatalf("GetOp: %v", err)
	}
	return op
}

func mustGetState(t *testing.T, s *Store) model.State {
	t.Helper()
	st, err := s.GetState(t.Context(), testPK)
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	return st
}

// TestConcurrentWriteSameRevision: two writes that read the same revision race;
// exactly one gets in, the loser gets ErrConditionFailed with the current row,
// and revision went up once.
func TestConcurrentWriteSameRevision(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))

	type result struct {
		status model.OpStatus
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for _, status := range []model.OpStatus{model.OpRunning, model.OpBlocked} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // both writers are released together
			w := UpdateRow(opKey("op-X"), 1, []Change{Set("status", status)})
			results <- result{status, s.Do(t.Context(), w)}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	var winner, loser *result
	for r := range results {
		switch {
		case r.err == nil && winner == nil:
			winner = &r
		case r.err != nil && loser == nil:
			loser = &r
		default:
			t.Fatalf("expected exactly one winner and one loser, got a second %+v", r)
		}
	}
	if winner == nil || loser == nil {
		t.Fatalf("winner=%v loser=%v: exactly one write must get in", winner, loser)
	}
	if !errors.Is(loser.err, ErrConditionFailed) {
		t.Fatalf("loser err = %v, want ErrConditionFailed", loser.err)
	}
	var cf *ConditionFailedError
	if !errors.As(loser.err, &cf) {
		t.Fatalf("loser err %T is not *ConditionFailedError", loser.err)
	}
	var current model.Op
	if err := cf.Decode(&current); err != nil {
		t.Fatal(err)
	}
	if current.Revision != 2 || current.Status != winner.status {
		t.Fatalf("current row in the error = rev %d status %s, want rev 2 status %s (the winner's)", current.Revision, current.Status, winner.status)
	}
	final := mustGetOp(t, s, "op-X")
	if final.Revision != 2 || final.Status != winner.status {
		t.Fatalf("final row = rev %d status %s, want rev 2 (incremented once) status %s", final.Revision, final.Status, winner.status)
	}
}

func TestCreateOnlyIfAbsent(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	first := model.Request{Key: model.Key{PK: testPK, SK: model.RequestSK("h1")}, OperationID: "op-A"}
	mustDo(t, s, Create(first))

	// The loser of a REQUEST race: a different operation id for the same hash.
	err := s.Do(t.Context(), Create(model.Request{Key: first.Key, OperationID: "op-B"}))
	if !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("second create: err = %v, want ErrConditionFailed", err)
	}
	var cf *ConditionFailedError
	if !errors.As(err, &cf) {
		t.Fatalf("err %T is not *ConditionFailedError", err)
	}
	var cur model.Request
	if err := cf.Decode(&cur); err != nil || cur.OperationID != "op-A" {
		t.Fatalf("current row = %+v, %v; want the winner's op-A", cur, err)
	}
	got, err := s.GetRequest(t.Context(), testPK, "h1")
	if err != nil || got.OperationID != "op-A" {
		t.Fatalf("stored row = %+v, %v; the failed create must not change it", got, err)
	}
	if fake.Len() != 1 {
		t.Fatalf("rows = %d, want 1", fake.Len())
	}
}

func TestCreateIsIdempotentForTheIdenticalRow(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	op := testOp("op-X", 1, model.OpPending)
	mustDo(t, s, Create(op))
	if err := s.Do(t.Context(), Create(op)); err != nil {
		t.Fatalf("re-creating the identical row (own write) = %v, want nil", err)
	}
	changed := op
	changed.PackageRef = "s3://other"
	if err := s.Do(t.Context(), Create(changed)); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("creating a different row at the same key = %v, want ErrConditionFailed", err)
	}
}

func TestUpdateRowIncrementsRevisionOnce(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))

	mustDo(t, s, UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpRunning), Set("phase", model.PhaseObserving)}))
	op := mustGetOp(t, s, "op-X")
	if op.Revision != 2 || op.Status != model.OpRunning || op.Phase != model.PhaseObserving {
		t.Fatalf("op = %+v", op)
	}

	// A stale writer (still believes revision 1) is rejected and sees revision 2.
	err := s.Do(t.Context(), UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpBlocked)}))
	if !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("stale write = %v, want ErrConditionFailed", err)
	}
	if got := mustGetOp(t, s, "op-X"); got.Revision != 2 || got.Status != model.OpRunning {
		t.Fatalf("stale write changed the row: %+v", got)
	}
}

func TestUpdateRowExtraConditionAndZeroRemoves(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	op := testOp("op-X", 1, model.OpBlocked)
	op.BlockReason, op.BlockedStep = model.BlockAWSResultUnknown, 2
	mustDo(t, s, Create(op))

	// The extra condition fails: nothing changes, revision stays.
	err := s.Do(t.Context(), UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpRunning)}, Eq("status", model.OpPending)))
	if !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("extra condition = %v, want ErrConditionFailed", err)
	}
	if got := mustGetOp(t, s, "op-X"); got.Revision != 1 || got.Status != model.OpBlocked {
		t.Fatalf("row changed after failed condition: %+v", got)
	}

	// A zero value on an omitempty attribute removes it (the model omits zeros).
	mustDo(t, s, UpdateRow(opKey("op-X"), 1,
		[]Change{Set("status", model.OpRunning), Set("blockedStep", int64(0)), Remove("blockReason")},
		Eq("blockedStep", int64(2))))
	got := mustGetOp(t, s, "op-X")
	if got.BlockedStep != 0 || got.BlockReason != "" || got.Status != model.OpRunning || got.Revision != 2 {
		t.Fatalf("row = %+v", got)
	}
}

func TestUpdateRowOnMissingRowDoesNotCreateIt(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	for name, w := range map[string]Write{
		"op":    UpdateRow(opKey("ghost"), 0, []Change{Set("status", model.OpRunning)}),
		"step":  UpdateRow(model.Key{PK: testPK, SK: model.StepSK("ghost", 1)}, 0, []Change{Set("status", model.StepConfirmed)}),
		"state": UpdateState(testPK, Fence{Owner: "", Epoch: 0}, []Change{Set("leaseOwner", "exec-1")}),
	} {
		err := s.Do(t.Context(), w)
		if !errors.Is(err, ErrConditionFailed) || !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrConditionFailed and ErrNotFound", name, err)
		}
		var cf *ConditionFailedError
		if errors.As(err, &cf) && cf.Current != nil {
			t.Errorf("%s: Current = %v, want nil", name, cf.Current)
		}
	}
	if fake.Len() != 0 {
		t.Fatalf("an update created %d row(s): UpdateItem is an upsert unless attribute_exists(PK) guards it", fake.Len())
	}
}

func TestUpdateRowOnStepWithoutRevisionAttribute(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	mustDo(t, s, Create(testStep("op-X", 1, model.StepIntent)))
	key := model.Key{PK: testPK, SK: model.StepSK("op-X", 1)}
	if raw, _ := fake.Get(key.PK, key.SK); raw["revision"] != nil {
		t.Fatalf("the model has no step revision, the row must not carry one yet")
	}
	mustDo(t, s, UpdateRow(key, 0, []Change{Set("status", model.StepConfirmed), Set("result", "errores v42 0.0%")}))
	if err := s.Do(t.Context(), UpdateRow(key, 0, []Change{Set("status", model.StepFailed)})); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("second write with revision 0 = %v, want ErrConditionFailed", err)
	}
	mustDo(t, s, UpdateRow(key, 1, []Change{Set("result", "again")}))
	step, err := s.GetStep(t.Context(), testPK, "op-X", 1)
	if err != nil || step.Status != model.StepConfirmed || step.Result != "again" {
		t.Fatalf("step = %+v, %v", step, err)
	}
	raw, _ := fake.Get(key.PK, key.SK)
	if got := intAttr(raw, "revision"); got != 2 {
		t.Fatalf("revision = %d, want 2", got)
	}
}

func TestStateFencingRejectsAnOldEpoch(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(testState("exec-1", 4)))

	// exec-2 takes over: fence is the identity it saw, the write moves to epoch 5.
	mustDo(t, s, UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4},
		[]Change{Set("leaseOwner", "exec-2"), Incr("leaseEpoch", 1), Set("leaseRunId", "4822/1")}))
	st := mustGetState(t, s)
	if st.LeaseOwner != "exec-2" || st.LeaseEpoch != 5 || st.LeaseRunID != "4822/1" {
		t.Fatalf("state after takeover = %+v", st)
	}

	// exec-1 was replaced but still writes with its old turn: rejected, nothing changes.
	for name, fence := range map[string]Fence{
		"old epoch, old owner":   {Owner: "exec-1", Epoch: 4},
		"right owner, old epoch": {Owner: "exec-2", Epoch: 4},
		"old owner, new epoch":   {Owner: "exec-1", Epoch: 5},
	} {
		err := s.Do(t.Context(), UpdateState(testPK, fence, []Change{Set("leaseExpiresAt", int64(1))}))
		if !errors.Is(err, ErrConditionFailed) {
			t.Errorf("%s: err = %v, want ErrConditionFailed", name, err)
		}
		var cf *ConditionFailedError
		if !errors.As(err, &cf) {
			t.Fatalf("%s: not a ConditionFailedError", name)
		}
		var cur model.State
		if err := cf.Decode(&cur); err != nil || cur.LeaseOwner != "exec-2" || cur.LeaseEpoch != 5 {
			t.Errorf("%s: current = %+v, %v; want exec-2/5", name, cur, err)
		}
	}
	if got := mustGetState(t, s); got != st {
		t.Fatalf("a fenced-out write changed STATE: %+v", got)
	}

	// The current owner renews.
	mustDo(t, s, UpdateState(testPK, Fence{Owner: "exec-2", Epoch: 5}, []Change{Set("leaseExpiresAt", int64(42))}))
	if got := mustGetState(t, s); got.LeaseExpiresAt != 42 {
		t.Fatalf("renew did not apply: %+v", got)
	}
}

func TestStateAcquireFromFreeStateAndExtraConditions(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	free := model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 12, LeaseEpoch: 3}
	mustDo(t, s, Create(free))

	acquire := func(owner string, gen int64) error {
		return s.Do(t.Context(), UpdateState(testPK, Fence{Owner: "", Epoch: 3},
			[]Change{Set("leaseOwner", owner), Set("leaseEpoch", int64(4)), Set("availability", model.AvailabilityBusy), Set("activeOperationId", "op-X")},
			Eq("availability", model.AvailabilityAvailable), Eq("generation", gen)))
	}
	if err := acquire("exec-1", 11); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("stale generation = %v, want ErrConditionFailed", err)
	}
	if err := acquire("exec-1", 12); err != nil {
		t.Fatal(err)
	}
	if err := acquire("exec-2", 12); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("second acquire = %v, want ErrConditionFailed (the service is busy)", err)
	}
	if st := mustGetState(t, s); st.LeaseOwner != "exec-1" || st.LeaseEpoch != 4 || st.ActiveOperationID != "op-X" {
		t.Fatalf("state = %+v", st)
	}

	// Releasing removes the owner (and a zero leaseExpiresAt is not stored).
	mustDo(t, s, UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4},
		[]Change{Remove("leaseOwner"), Set("leaseExpiresAt", int64(0)), Set("availability", model.AvailabilityAvailable), Remove("activeOperationId")}))
	if st := mustGetState(t, s); st.LeaseOwner != "" || st.LeaseExpiresAt != 0 || st.Availability != model.AvailabilityAvailable || st.LeaseEpoch != 4 {
		t.Fatalf("state after release = %+v", st)
	}
}

func TestTransactIsAllOrNothing(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(testState("", 3)))
	existing := testOp("op-X", 1, model.OpRunning)
	mustDo(t, s, Create(existing))
	before := mustGetState(t, s)

	reserve := UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-1"), Set("leaseEpoch", int64(4))})
	// op-X exists: the Create fails, so the STATE change must not apply.
	err := s.Transact(t.Context(), reserve, Create(testOp("op-X", 1, model.OpPending)))
	if !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("Transact = %v, want ErrTransactionCanceled", err)
	}
	var tc *TransactionCanceledError
	if !errors.As(err, &tc) || len(tc.Reasons) != 2 {
		t.Fatalf("err %v is not a TransactionCanceledError with 2 reasons", err)
	}
	if tc.Reasons[0].Code != "None" || tc.Reasons[0].ConditionFailed() {
		t.Errorf("reason[0] = %+v, want None (this op was fine)", tc.Reasons[0])
	}
	if !tc.Reasons[1].ConditionFailed() || tc.Reasons[1].Key != existing.Key {
		t.Errorf("reason[1] = %+v, want ConditionalCheckFailed on %v", tc.Reasons[1], existing.Key)
	}
	var cur model.Op
	if err := tc.Reasons[1].Decode(&cur); err != nil || cur != existing {
		t.Errorf("reason[1] current row = %+v, %v; want %+v", cur, err, existing)
	}
	if got := mustGetState(t, s); got != before {
		t.Fatalf("STATE changed although the transaction was canceled: %+v", got)
	}

	// A second failing op: both reasons are reported.
	err = s.Transact(t.Context(),
		UpdateState(testPK, Fence{Owner: "someone", Epoch: 3}, []Change{Set("leaseExpiresAt", int64(1))}),
		Create(testOp("op-X", 1, model.OpPending)))
	if !errors.As(err, &tc) || !tc.Reasons[0].ConditionFailed() || !tc.Reasons[1].ConditionFailed() {
		t.Fatalf("both ops failed, reasons = %+v (%v)", tc, err)
	}

	// With a free op id everything applies together.
	mustDo(t, s, Create(testOp("op-Y", 1, model.OpPending)))
	if err := s.Transact(t.Context(), reserve, Create(testStep("op-Y", 1, model.StepIntent))); err != nil {
		t.Fatalf("Transact: %v", err)
	}
	if st := mustGetState(t, s); st.LeaseOwner != "exec-1" || st.LeaseEpoch != 4 {
		t.Fatalf("STATE = %+v", st)
	}
	if _, err := s.GetStep(t.Context(), testPK, "op-Y", 1); err != nil {
		t.Fatalf("step not written: %v", err)
	}
}

func TestTransactRejectsBadShapesBeforeCallingDynamoDB(t *testing.T) {
	t.Parallel()
	s, _, g := newTestStore(t)
	upd := func(id string) Write { return UpdateRow(opKey(id), 1, []Change{Set("status", model.OpRunning)}) }

	var many []Write
	for i := range MaxTransactItems + 1 {
		many = append(many, Create(testStep("op-X", int64(i+1), model.StepIntent)))
	}
	exactly := many[:MaxTransactItems]

	cases := map[string][]Write{
		"empty":                 nil,
		"same item twice":       {upd("op-X"), upd("op-X")},
		"create and update":     {Create(testOp("op-X", 1, model.OpPending)), upd("op-X")},
		"101 writes":            many,
		"unbuildable write":     {upd("op-X"), UpdateRow(opKey("op-Y"), 1, []Change{Set("nope", 1)})},
		"update of STATE as op": {UpdateRow(model.Key{PK: testPK, SK: model.SKState}, 1, []Change{Set("availability", "x")})},
	}
	for name, ws := range cases {
		if err := s.Transact(t.Context(), ws...); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", name, err)
		}
	}
	if g.Calls() != 0 {
		t.Fatalf("%d call(s) reached DynamoDB; invalid transactions must be refused first", g.Calls())
	}
	if err := s.Transact(t.Context(), exactly...); err != nil {
		t.Fatalf("a transaction of exactly %d writes must work: %v", MaxTransactItems, err)
	}
}

func TestCheckGuardsATransactionWithoutWritingTheRow(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(testState("exec-1", 4)))
	stateKey := model.Key{PK: testPK, SK: model.SKState}

	if err := s.Do(t.Context(), Check(stateKey, Eq("generation", int64(12)))); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Check outside a transaction = %v, want ErrInvalidInput", err)
	}
	if err := s.Transact(t.Context(), Check(stateKey, Eq("generation", int64(12))), Create(testOp("op-A", 1, model.OpPending))); err != nil {
		t.Fatalf("passing check: %v", err)
	}
	err := s.Transact(t.Context(), Check(stateKey, Eq("generation", int64(99))), Create(testOp("op-B", 1, model.OpPending)))
	if !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("failing check = %v, want ErrTransactionCanceled", err)
	}
	if _, err := s.GetOp(t.Context(), testPK, "op-B"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("op-B was written although the check failed: %v", err)
	}
}

func TestInvalidChangesAreRefusedBeforeCallingDynamoDB(t *testing.T) {
	t.Parallel()
	s, _, g := newTestStore(t)
	key := opKey("op-X")
	for name, w := range map[string]Write{
		"unknown attribute":      UpdateRow(key, 1, []Change{Set("bogus", 1)}),
		"unknown in cond":        UpdateRow(key, 1, []Change{Set("status", "x")}, Eq("bogus", 1)),
		"attribute of other row": UpdateRow(key, 1, []Change{Set("leaseOwner", "x")}),
		"set revision":           UpdateRow(key, 1, []Change{Set("revision", 9)}),
		"set PK":                 UpdateRow(key, 1, []Change{Set("PK", "x")}),
		"set SK":                 UpdateRow(key, 1, []Change{Set("SK", "x")}),
		"same attribute twice":   UpdateRow(key, 1, []Change{Set("status", "a"), Set("status", "b")}),
		"no changes":             UpdateRow(key, 1, nil),
		"nil value":              UpdateRow(key, 1, []Change{Set("status", nil)}),
		"negative revision":      UpdateRow(key, -1, []Change{Set("status", "a")}),
		"request row":            UpdateRow(model.Key{PK: testPK, SK: model.RequestSK("h")}, 1, []Change{Set("operationId", "x")}),
		"bad pk":                 UpdateRow(model.Key{PK: "x", SK: model.OpSK("a")}, 1, []Change{Set("status", "a")}),
		"state: set epoch twice": UpdateState(testPK, Fence{}, []Change{Set("leaseEpoch", 1), Incr("leaseEpoch", 1)}),
		"state: negative fence":  UpdateState(testPK, Fence{Epoch: -1}, []Change{Set("leaseOwner", "a")}),
		"empty Or":               UpdateRow(key, 1, []Change{Set("status", "a")}, Or()),
		"zero Cond":              UpdateRow(key, 1, []Change{Set("status", "a")}, Cond{}),
		"zero Write":             {},
	} {
		if err := s.Do(t.Context(), w); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", name, err)
		}
	}
	if g.Calls() != 0 {
		t.Fatalf("%d call(s) reached DynamoDB", g.Calls())
	}
}

func TestAWriteCanBeRunAgain(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))
	w := UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpRunning)})
	mustDo(t, s, w)
	// A different process moved it on; the stale Write is not ours any more.
	mustDo(t, s, UpdateRow(opKey("op-X"), 2, []Change{Set("status", model.OpBlocked)}))
	if err := s.Do(t.Context(), w); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("re-run of a stale write = %v, want ErrConditionFailed", err)
	}
}

// TestOwnWriteAfterALostResponse: the write was applied but the answer was lost.
// The retry fails its condition against its own result and must succeed once.
func TestOwnWriteAfterALostResponse(t *testing.T) {
	t.Parallel()
	for _, sdkRetry := range []bool{false, true} {
		name := "caller retries after a timeout"
		if sdkRetry {
			name = "the SDK retry sees the conditional failure"
		}
		t.Run("update row/"+name, func(t *testing.T) {
			t.Parallel()
			s, lost := newLostStore(t, sdkRetry)
			mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))
			w := UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpRunning)})
			lost.arm()
			firstErr := s.Do(t.Context(), w)
			if !sdkRetry {
				assertAmbiguous(t, firstErr)
				firstErr = s.Do(t.Context(), w)
			}
			if firstErr != nil {
				t.Fatalf("own write = %v, want nil (idempotent success)", firstErr)
			}
			if op := mustGetOp(t, s, "op-X"); op.Revision != 2 || op.Status != model.OpRunning {
				t.Fatalf("op = %+v, want revision incremented once", op)
			}
		})
		t.Run("create/"+name, func(t *testing.T) {
			t.Parallel()
			s, lost := newLostStore(t, sdkRetry)
			w := Create(testOp("op-X", 1, model.OpPending))
			lost.arm()
			err := s.Do(t.Context(), w)
			if !sdkRetry {
				assertAmbiguous(t, err)
				err = s.Do(t.Context(), w)
			}
			if err != nil {
				t.Fatalf("own create = %v, want nil", err)
			}
		})
		t.Run("state acquire/"+name, func(t *testing.T) {
			t.Parallel()
			s, lost := newLostStore(t, sdkRetry)
			mustDo(t, s, Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, LeaseEpoch: 3}))
			w := UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", int64(4))})
			lost.arm()
			err := s.Do(t.Context(), w)
			if !sdkRetry {
				assertAmbiguous(t, err)
				err = s.Do(t.Context(), w)
			}
			if err != nil {
				t.Fatalf("own acquire = %v, want nil", err)
			}
			if st := mustGetState(t, s); st.LeaseOwner != "exec-2" || st.LeaseEpoch != 4 {
				t.Fatalf("state = %+v", st)
			}
		})
		t.Run("transaction/"+name, func(t *testing.T) {
			t.Parallel()
			s, lost := newLostStore(t, sdkRetry)
			mustDo(t, s, Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, LeaseEpoch: 3}))
			txn := []Write{
				UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", int64(4))}),
				Create(testOp("op-X", 1, model.OpPending)),
			}
			lost.arm()
			err := s.Transact(t.Context(), txn...)
			if !sdkRetry {
				assertAmbiguous(t, err)
				err = s.Transact(t.Context(), txn...)
			}
			if err != nil {
				t.Fatalf("own transaction = %v, want nil", err)
			}
			if st := mustGetState(t, s); st.LeaseOwner != "exec-2" || st.LeaseEpoch != 4 {
				t.Fatalf("state = %+v", st)
			}
			mustGetOp(t, s, "op-X")
		})
		t.Run("transaction with a renewal/"+name, func(t *testing.T) {
			t.Parallel()
			s, lost := newLostStore(t, sdkRetry)
			mustDo(t, s, Create(testState("exec-1", 4)))
			// Same lease identity: the replay still passes its condition.
			txn := []Write{
				UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4}, []Change{Set("leaseExpiresAt", int64(77))}),
				Create(testStep("op-X", 1, model.StepIntent)),
			}
			lost.arm()
			err := s.Transact(t.Context(), txn...)
			if !sdkRetry {
				assertAmbiguous(t, err)
				err = s.Transact(t.Context(), txn...)
			}
			if err != nil {
				t.Fatalf("own transaction = %v, want nil", err)
			}
			if st := mustGetState(t, s); st.LeaseExpiresAt != 77 {
				t.Fatalf("state = %+v", st)
			}
		})
	}
}

// assertAmbiguous checks a transient error is returned as is: not typed as state.
func assertAmbiguous(t *testing.T, err error) {
	t.Helper()
	var ne net.Error
	if err == nil || !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("first call = %v, want the wrapped timeout", err)
	}
	for _, typed := range []error{ErrConditionFailed, ErrTransactionCanceled, ErrNotFound, ErrInvalidInput} {
		if errors.Is(err, typed) {
			t.Fatalf("a transient error must not be typed as %v", typed)
		}
	}
}

// TestRetryAfterALostResponseThatSomeoneElseOvertook: the response was lost and,
// before the retry, another process changed the row. The retry is not our own
// write any more and must say so, with the current row.
func TestRetryAfterALostResponseThatSomeoneElseOvertook(t *testing.T) {
	t.Parallel()
	t.Run("op row", func(t *testing.T) {
		t.Parallel()
		s, lost := newLostStore(t, false)
		mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))
		w := UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpRunning)})
		lost.arm()
		assertAmbiguous(t, s.Do(t.Context(), w))
		mustDo(t, s, UpdateRow(opKey("op-X"), 2, []Change{Set("status", model.OpBlocked)}))
		if err := s.Do(t.Context(), w); !errors.Is(err, ErrConditionFailed) {
			t.Fatalf("retry = %v, want ErrConditionFailed", err)
		}
	})
	t.Run("state", func(t *testing.T) {
		t.Parallel()
		s, lost := newLostStore(t, false)
		mustDo(t, s, Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, LeaseEpoch: 3}))
		w := UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", int64(4))})
		lost.arm()
		assertAmbiguous(t, s.Do(t.Context(), w))
		mustDo(t, s, UpdateState(testPK, Fence{Owner: "exec-2", Epoch: 4}, []Change{Set("leaseOwner", "exec-3"), Set("leaseEpoch", int64(5))}))
		if err := s.Do(t.Context(), w); !errors.Is(err, ErrConditionFailed) {
			t.Fatalf("retry = %v, want ErrConditionFailed (exec-3 holds epoch 5)", err)
		}
	})
	t.Run("transaction", func(t *testing.T) {
		t.Parallel()
		s, lost := newLostStore(t, false)
		mustDo(t, s, Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, LeaseEpoch: 3}))
		txn := []Write{
			UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", int64(4))}),
			Create(testOp("op-X", 1, model.OpPending)),
		}
		lost.arm()
		assertAmbiguous(t, s.Transact(t.Context(), txn...))
		mustDo(t, s, UpdateState(testPK, Fence{Owner: "exec-2", Epoch: 4}, []Change{Set("leaseOwner", "exec-3"), Set("leaseEpoch", int64(5))}))
		if err := s.Transact(t.Context(), txn...); !errors.Is(err, ErrTransactionCanceled) {
			t.Fatalf("retry = %v, want ErrTransactionCanceled", err)
		}
	})
	t.Run("renewal transaction whose create belongs to someone else", func(t *testing.T) {
		t.Parallel()
		s, _, _ := newTestStore(t)
		mustDo(t, s, Create(testState("exec-1", 4)))
		other := testStep("op-X", 1, model.StepIntent)
		other.ExecutionID = "someone-else"
		mustDo(t, s, Create(other))
		err := s.Transact(t.Context(),
			UpdateState(testPK, Fence{Owner: "exec-1", Epoch: 4}, []Change{Set("leaseExpiresAt", int64(77))}),
			Create(testStep("op-X", 1, model.StepIntent)))
		if !errors.Is(err, ErrTransactionCanceled) {
			t.Fatalf("err = %v, want ErrTransactionCanceled: the STATE write passing does not make the replay ours", err)
		}
		if st := mustGetState(t, s); st.LeaseExpiresAt == 77 {
			t.Fatal("the renewal applied although the transaction was canceled")
		}
	})
}

// TestTwoWritersWithTheSameValuesAreOneWrite documents the own-write criterion
// boundary: two writers that set the same values on the same revision end in the
// same row, so the second one is reported as an idempotent success and revision
// goes up once.
func TestTwoWritersWithTheSameValuesAreOneWrite(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))
	w := UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpRunning)})
	mustDo(t, s, w)
	mustDo(t, s, w)
	if op := mustGetOp(t, s, "op-X"); op.Revision != 2 {
		t.Fatalf("revision = %d, want 2", op.Revision)
	}
}

func TestTransientErrorsAreWrappedNotTyped(t *testing.T) {
	t.Parallel()
	throttle := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
	s, err := New(failingDB{err: throttle}, testTable)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	errs := map[string]error{
		"get":      func() error { _, err := s.GetOp(ctx, testPK, "x"); return err }(),
		"list":     func() error { _, err := s.ListSteps(ctx, testPK, "x"); return err }(),
		"create":   s.Do(ctx, Create(testOp("x", 1, model.OpPending))),
		"update":   s.Do(ctx, UpdateRow(opKey("x"), 1, []Change{Set("status", "a")})),
		"transact": s.Transact(ctx, Create(testOp("x", 1, model.OpPending))),
	}
	for name, err := range errs {
		var api smithy.APIError
		if !errors.As(err, &api) || api.ErrorCode() != "ThrottlingException" {
			t.Errorf("%s: err = %v, want the wrapped throttling error", name, err)
		}
		for _, typed := range []error{ErrConditionFailed, ErrTransactionCanceled, ErrNotFound, ErrInvalidInput} {
			if errors.Is(err, typed) {
				t.Errorf("%s: transient error typed as %v", name, typed)
			}
		}
	}
}

// failingDB fails every call with err.
type failingDB struct{ err error }

var _ awsapi.DynamoDB = failingDB{}

func (f failingDB) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return nil, f.err
}

func (f failingDB) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, f.err
}

func (f failingDB) UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	return nil, f.err
}

func (f failingDB) DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return nil, f.err
}

func (f failingDB) Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return nil, f.err
}

func (f failingDB) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return nil, f.err
}
