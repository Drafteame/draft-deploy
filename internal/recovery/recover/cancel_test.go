package recover

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// cancelSetup seeds a service with op1 open and the lease of a dead run.
func cancelSetup(e *statusEnv, steps ...model.Step) string {
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, model.AvailabilityBusy, "op1")
	st.LeaseOwner, st.LeaseEpoch, st.LeaseRunID = "run-old", 4, "5/1"
	st.LeaseExpiresAt = statusTestNow.UnixMilli() - 1000 // expired
	e.put(st, statusTestOp(pk, "op1", model.OpRunning))
	for _, s := range steps {
		e.put(s)
	}
	return pk
}

func cancelReq(reason string) CancelRequest {
	return CancelRequest{
		Account: "111111111111", Region: "us-east-1", Service: "orders", Stage: "prod",
		Owner: "cancel:9/1:aa", RunID: "9/1", Reason: reason,
	}
}

func cancelOver(e *statusEnv) (*Canceller, *statusTestLease) {
	l := &statusTestLease{st: e.st}
	return NewCanceller(e.st, l), l
}

func TestCancelWithoutStepsCancelsAndFreesService(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	c, lease := cancelOver(e)

	res, err := c.Cancel(t.Context(), cancelReq("wrong package"))
	if err != nil {
		t.Fatal(err)
	}
	if res.OperationID != "op1" || res.Generation != 7 {
		t.Fatalf("res %+v", res)
	}
	st, _ := e.st.GetState(t.Context(), pk)
	if st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.LeaseExpiresAt != 0 || st.LeaseRunID != "" {
		t.Fatalf("state %+v", st)
	}
	if st.Generation != 7 {
		t.Fatalf("generation moved to %d: nothing was deployed", st.Generation)
	}
	if st.LeaseEpoch != 5 {
		t.Fatalf("epoch %d, want 5 (acquired once)", st.LeaseEpoch)
	}
	op, _ := e.st.GetOp(t.Context(), pk, "op1")
	if op.Status != model.OpCancelled || op.Phase != model.PhaseDone || op.Revision != 2 {
		t.Fatalf("op %+v", op)
	}
	if lease.acquires != 1 || lease.releases != 0 {
		t.Fatalf("acquires=%d releases=%d", lease.acquires, lease.releases)
	}
}

func TestCancelWithOnlyPreflightStepStillCancels(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	cancelSetup(e, statusTestStep(pk, "op1", 1, model.StepPreflight, model.StepConfirmed),
		statusTestStep(pk, "op1", 2, model.StepPreflight, model.StepIntent))
	c, _ := cancelOver(e)
	if _, err := c.Cancel(t.Context(), cancelReq("changed my mind")); err != nil {
		t.Fatal(err)
	}
	op, _ := e.st.GetOp(t.Context(), pk, "op1")
	if op.Status != model.OpCancelled {
		t.Fatalf("op %+v", op)
	}
}

func TestCancelRefusesAfterAnyMutatingStep(t *testing.T) {
	t.Parallel()
	kinds := []model.StepKind{
		model.StepCreateFunction, model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion,
		model.StepUpdateUnpublishedField, model.StepUpdateAlias, model.StepValidateStage, model.StepValidateService,
		model.StepEnsureIAM, model.StepReconcileHTTPAPI, model.StepSyncTriggers, model.StepDeleteFunction,
		model.StepTakeover, model.StepAdopt,
	}
	statuses := []model.StepStatus{model.StepIntent, model.StepUnknown, model.StepConfirmed, model.StepFailed}
	for _, k := range kinds {
		for _, s := range statuses {
			t.Run(string(k)+"/"+string(s), func(t *testing.T) {
				t.Parallel()
				e := newStatusEnv(t)
				pk := statusTestPK("orders", "prod")
				cancelSetup(e, statusTestStep(pk, "op1", 1, model.StepPreflight, model.StepConfirmed), statusTestStep(pk, "op1", 2, k, s))
				c, lease := cancelOver(e)

				_, err := c.Cancel(t.Context(), cancelReq("oops"))
				var cc *CannotCancelError
				if !errors.Is(err, ErrCannotCancel) || !errors.As(err, &cc) {
					t.Fatalf("err=%v", err)
				}
				if len(cc.Steps) != 1 || cc.Steps[0].Number != 2 || cc.Steps[0].Kind != k || cc.Steps[0].Status != s {
					t.Fatalf("steps %+v", cc.Steps)
				}
				for _, w := range []string{"resume", "rollback"} {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("error does not mention %s: %v", w, err)
					}
				}
				op, _ := e.st.GetOp(t.Context(), pk, "op1")
				st, _ := e.st.GetState(t.Context(), pk)
				if op.Status != model.OpRunning || st.ActiveOperationID != "op1" || st.Availability != model.AvailabilityBusy {
					t.Fatalf("something changed: op=%+v state=%+v", op, st)
				}
				if st.LeaseOwner != "" || lease.releases != 1 {
					t.Fatalf("the reservation was not given back: owner=%q releases=%d", st.LeaseOwner, lease.releases)
				}
			})
		}
	}
}

func TestCancelRefusesRollingBackOperation(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, model.AvailabilityBusy, "op1")
	op := statusTestOp(pk, "op1", model.OpRollingBack)
	op.Direction = model.DirectionRollback
	e.put(st, op)
	c, _ := cancelOver(e)
	_, err := c.Cancel(t.Context(), cancelReq("x"))
	if !errors.Is(err, ErrCannotCancel) {
		t.Fatalf("err=%v", err)
	}
}

func TestCancelWithoutReasonIsAnInputError(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"", "   \t"} {
		e := newStatusEnv(t)
		pk := cancelSetup(e)
		c, lease := cancelOver(e)
		_, err := c.Cancel(t.Context(), cancelReq(reason))
		if !errors.Is(err, ErrCancelInput) {
			t.Fatalf("reason %q: err=%v", reason, err)
		}
		st, _ := e.st.GetState(t.Context(), pk)
		if lease.acquires != 0 || st.LeaseOwner != "run-old" {
			t.Fatalf("nothing may be touched without a reason: acquires=%d state=%+v", lease.acquires, st)
		}
	}
}

func TestCancelRefusesWhileAnotherDeployHoldsTheService(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, model.AvailabilityBusy, "op1")
	st.LeaseOwner, st.LeaseEpoch, st.LeaseRunID = "run-live", 4, "77/2"
	st.LeaseExpiresAt = statusTestNow.UnixMilli() + 60_000
	e.put(st, statusTestOp(pk, "op1", model.OpRunning))
	c, _ := cancelOver(e)

	_, err := c.Cancel(t.Context(), cancelReq("let me in"))
	var busy *CancelBusyError
	if !errors.Is(err, ErrCancelBusy) || !errors.As(err, &busy) {
		t.Fatalf("err=%v", err)
	}
	if busy.OperationID != "op1" || busy.RunID != "77/2" || busy.Owner != "run-live" {
		t.Fatalf("busy %+v", busy)
	}
	if !strings.Contains(err.Error(), "busy with deploy op1") {
		t.Fatalf("message %q", err.Error())
	}
	cur, _ := e.st.GetState(t.Context(), pk)
	if cur.LeaseOwner != "run-live" || cur.LeaseEpoch != 4 || cur.ActiveOperationID != "op1" {
		t.Fatalf("the live deploy was disturbed: %+v", cur)
	}
}

func TestCancelBlockedServiceNobodyRuns(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	op := statusTestOp(pk, "op1", model.OpBlocked)
	op.BlockReason = model.BlockAWSError
	e.put(statusTestState(pk, model.AvailabilityBlocked, "op1"), op) // no lease at all
	c, _ := cancelOver(e)
	if _, err := c.Cancel(t.Context(), cancelReq("never started")); err != nil {
		t.Fatal(err)
	}
	st, _ := e.st.GetState(t.Context(), pk)
	if st.Availability != model.AvailabilityAvailable {
		t.Fatalf("state %+v", st)
	}
}

func TestCancelNothingToCancel(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""))
	c, lease := cancelOver(e)
	if _, err := c.Cancel(t.Context(), cancelReq("x")); !errors.Is(err, ErrNothingToCancel) {
		t.Fatalf("err=%v", err)
	}
	other := cancelReq("x")
	other.Service = "ghost"
	if _, err := c.Cancel(t.Context(), other); !errors.Is(err, ErrNothingToCancel) {
		t.Fatalf("err=%v", err)
	}
	if lease.acquires != 0 {
		t.Fatal("must not acquire when there is nothing to cancel")
	}
}

func TestCancelFinalOperationIsNothingToCancel(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	e.put(statusTestState(pk, model.AvailabilityBusy, "op1"), statusTestOp(pk, "op1", model.OpSucceeded))
	c, lease := cancelOver(e)
	if _, err := c.Cancel(t.Context(), cancelReq("x")); !errors.Is(err, ErrNothingToCancel) {
		t.Fatalf("err=%v", err)
	}
	if lease.releases != 1 {
		t.Fatalf("releases=%d", lease.releases)
	}
}

func TestCancelRaceBetweenTwoCancelsOneWins(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	c, _ := cancelOver(e)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := cancelReq("race")
			req.Owner = "cancel:9/1:" + string(rune('a'+i))
			_, errs[i] = c.Cancel(context.Background(), req)
		}()
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ErrCancelBusy), errors.Is(err, ErrNothingToCancel), errors.Is(err, ErrCancelConflict):
		default:
			t.Fatalf("unexpected error %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d cancels won: %v", wins, errs)
	}
	op, _ := e.st.GetOp(t.Context(), pk, "op1")
	st, _ := e.st.GetState(t.Context(), pk)
	if op.Status != model.OpCancelled || op.Revision != 2 || st.Generation != 7 {
		t.Fatalf("op=%+v state=%+v", op, st)
	}
}

// racingStore lets a test change rows between cancel's reads and its write.
type racingStore struct {
	cancelStore
	beforeTransact func()
}

func (r racingStore) Transact(ctx context.Context, ws ...store.Write) error {
	r.beforeTransact()
	return r.cancelStore.Transact(ctx, ws...)
}

func TestCancelWriteFailsWhenTheOpChangedMeanwhile(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	lease := &statusTestLease{st: e.st}
	c := NewCanceller(racingStore{cancelStore: e.st, beforeTransact: func() {
		// Someone moves the OP row under the same reservation turn.
		err := e.st.Do(context.Background(), store.UpdateRow(model.Key{PK: pk, SK: model.OpSK("op1")}, 1,
			[]store.Change{store.Set("phase", model.PhaseObserving)}))
		if err != nil {
			t.Error(err)
		}
	}}, lease)

	_, err := c.Cancel(t.Context(), cancelReq("race"))
	if !errors.Is(err, ErrCancelConflict) || !errors.Is(err, store.ErrTransactionCanceled) {
		t.Fatalf("err=%v", err)
	}
	st, _ := e.st.GetState(t.Context(), pk)
	op, _ := e.st.GetOp(t.Context(), pk, "op1")
	if op.Status != model.OpRunning || st.ActiveOperationID != "op1" || st.Availability != model.AvailabilityBusy {
		t.Fatalf("nothing may be applied: op=%+v state=%+v", op, st)
	}
	if lease.releases != 1 || st.LeaseOwner != "" {
		t.Fatalf("releases=%d owner=%q", lease.releases, st.LeaseOwner)
	}
}

func TestCancelWriteFailsWithAStaleFence(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	// A takeover bumps the epoch after cancel acquired: cancel's fence is stale.
	c := NewCanceller(racingStore{cancelStore: e.st, beforeTransact: func() {
		cur, _ := e.st.GetState(context.Background(), pk)
		err := e.st.Do(context.Background(), store.UpdateState(pk, store.Fence{Owner: cur.LeaseOwner, Epoch: cur.LeaseEpoch},
			[]store.Change{store.Set("leaseOwner", "taker"), store.Incr("leaseEpoch", 1)}))
		if err != nil {
			t.Error(err)
		}
	}}, &statusTestLease{st: e.st})

	_, err := c.Cancel(t.Context(), cancelReq("late"))
	if !errors.Is(err, ErrCancelConflict) {
		t.Fatalf("err=%v", err)
	}
	st, _ := e.st.GetState(t.Context(), pk)
	op, _ := e.st.GetOp(t.Context(), pk, "op1")
	if op.Status != model.OpRunning || st.LeaseOwner != "taker" || st.ActiveOperationID != "op1" {
		t.Fatalf("op=%+v state=%+v", op, st)
	}
}

func TestCancelWriteFailsWhenGenerationMoved(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	c := NewCanceller(racingStore{cancelStore: e.st, beforeTransact: func() {
		cur, _ := e.st.GetState(context.Background(), pk)
		err := e.st.Do(context.Background(), store.UpdateState(pk, store.Fence{Owner: cur.LeaseOwner, Epoch: cur.LeaseEpoch},
			[]store.Change{store.Set("generation", int64(8))}))
		if err != nil {
			t.Error(err)
		}
	}}, &statusTestLease{st: e.st})
	if _, err := c.Cancel(t.Context(), cancelReq("late")); !errors.Is(err, ErrCancelConflict) {
		t.Fatalf("err=%v", err)
	}
}

type failingLease struct{ err error }

func (f failingLease) Acquire(context.Context, string, string, string) (store.Fence, error) {
	return store.Fence{}, f.err
}
func (f failingLease) Release(context.Context, string, store.Fence) error { return nil }

func TestCancelLeaseFailureThatIsNotBusyPropagates(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	cancelSetup(e)
	boom := errors.New("throttled")
	_, err := NewCanceller(e.st, failingLease{boom}).Cancel(t.Context(), cancelReq("x"))
	if !errors.Is(err, boom) || errors.Is(err, ErrCancelBusy) {
		t.Fatalf("err=%v", err)
	}
}

// Kills the mutation that drops Eq("activeOperationId") from the transaction:
// only the active operation changes under the same fence, so only that
// condition can reject the write.
func TestCancelWriteFailsWhenActiveOperationChanged(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	c := NewCanceller(racingStore{cancelStore: e.st, beforeTransact: func() {
		cur, _ := e.st.GetState(context.Background(), pk)
		err := e.st.Do(context.Background(), store.UpdateState(pk, store.Fence{Owner: cur.LeaseOwner, Epoch: cur.LeaseEpoch},
			[]store.Change{store.Set("activeOperationId", "op2")}))
		if err != nil {
			t.Error(err)
		}
	}}, &statusTestLease{st: e.st})
	_, err := c.Cancel(t.Context(), cancelReq("late"))
	if !errors.Is(err, ErrCancelConflict) {
		t.Fatalf("err=%v", err)
	}
	op, _ := e.st.GetOp(t.Context(), pk, "op1")
	st, _ := e.st.GetState(t.Context(), pk)
	if op.Status != model.OpRunning || st.ActiveOperationID != "op2" || st.Availability != model.AvailabilityBusy {
		t.Fatalf("nothing may be applied: op=%+v state=%+v", op, st)
	}
}

func TestCancelWritesActorAndReasonOnTheCancelledOp(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	c, _ := cancelOver(e)
	req := cancelReq("  wrong package  ")
	req.Actor = telemetry.ActorHash("octocat")

	if _, err := c.Cancel(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	op, _ := e.st.GetOp(t.Context(), pk, "op1")
	if op.Status != model.OpCancelled || op.CancelReason != "wrong package" || op.CancelActor != telemetry.ActorHash("octocat").String() {
		t.Fatalf("op %+v", op)
	}
	if strings.Contains(op.CancelActor, "octocat") || !strings.HasPrefix(op.CancelActor, "sha256:") {
		t.Fatalf("cancelActor must be a hash: %q", op.CancelActor)
	}
	if op.AdoptActor != "" || op.AdoptReason != "" {
		t.Fatalf("adopt fields must stay empty: %+v", op)
	}
}

func TestCancelWithoutActorWritesNoActor(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	c, _ := cancelOver(e)
	if _, err := c.Cancel(t.Context(), cancelReq("no actor")); err != nil {
		t.Fatal(err)
	}
	op, _ := e.st.GetOp(t.Context(), pk, "op1")
	if op.CancelActor != "" || op.CancelReason != "no actor" {
		t.Fatalf("op %+v", op)
	}
}

func TestCancelActorFromEnv(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"triggering actor wins": {map[string]string{"GITHUB_TRIGGERING_ACTOR": "alice", "GITHUB_ACTOR": "bob"}, telemetry.ActorHash("alice").String()},
		"falls back to actor":   {map[string]string{"GITHUB_ACTOR": "bob"}, telemetry.ActorHash("bob").String()},
		"laptop is a role":      {nil, "role:operator"},
	} {
		if got := CancelActorFromEnv(env(tc.env)).String(); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// A bad reason is refused BEFORE the turn: no lease acquired, no write of any
// kind, the op and the state exactly as they were.
func TestCancelInvalidReasonWritesNothingNotEvenTheTurn(t *testing.T) {
	t.Parallel()
	for name, reason := range map[string]string{
		"empty":       "",
		"blank":       "  \t ",
		"multi-line":  "first\nsecond",
		"carriage":    "a\rb",
		"control":     "a\x00b",
		"too long":    strings.Repeat("x", MaxAdoptReasonBytes+1),
		"invalid utf": "a\xffb",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newStatusEnv(t)
			pk := cancelSetup(e)
			before, _ := e.st.GetState(t.Context(), pk)
			opBefore, _ := e.st.GetOp(t.Context(), pk, "op1")
			c, lease := cancelOver(e)
			req := cancelReq(reason)
			req.Actor = telemetry.ActorHash("octocat")

			_, err := c.Cancel(t.Context(), req)
			if !errors.Is(err, ErrCancelInput) {
				t.Fatalf("err=%v", err)
			}
			after, _ := e.st.GetState(t.Context(), pk)
			opAfter, _ := e.st.GetOp(t.Context(), pk, "op1")
			if lease.acquires != 0 || lease.releases != 0 || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(opBefore, opAfter) {
				t.Fatalf("something was written: acquires=%d state %+v -> %+v op %+v -> %+v", lease.acquires, before, after, opBefore, opAfter)
			}
		})
	}
}

func TestCancelReasonAtTheLimitIsAccepted(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	c, _ := cancelOver(e)
	reason := strings.Repeat("x", MaxAdoptReasonBytes)
	if _, err := c.Cancel(t.Context(), cancelReq(reason)); err != nil {
		t.Fatal(err)
	}
	if op, _ := e.st.GetOp(t.Context(), pk, "op1"); op.CancelReason != reason {
		t.Fatalf("reason not stored whole: %d bytes", len(op.CancelReason))
	}
}

// A refusal never writes the audit fields.
func TestCancelRefusalWritesNoActorNorReason(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	cancelSetup(e, statusTestStep(pk, "op1", 1, model.StepPreflight, model.StepConfirmed), statusTestStep(pk, "op1", 2, model.StepUpdateAlias, model.StepConfirmed))
	c, _ := cancelOver(e)
	req := cancelReq("nope")
	req.Actor = telemetry.ActorHash("octocat")
	if _, err := c.Cancel(t.Context(), req); !errors.Is(err, ErrCannotCancel) {
		t.Fatalf("err=%v", err)
	}
	op, _ := e.st.GetOp(t.Context(), pk, "op1")
	if op.CancelActor != "" || op.CancelReason != "" || op.Status != model.OpRunning {
		t.Fatalf("op %+v", op)
	}
}
