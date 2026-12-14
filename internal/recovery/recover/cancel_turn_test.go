package recover

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// These tests run cancel over the real StoreCancelLease (the fence and the
// lease conditions are evaluated by the store fake), not over the reduced fake
// of cancel_test.go.

// cancelSeed seeds op1 with the given op status, service availability and lease
// (owner "" means none) and the steps.
func cancelSeed(e *statusEnv, av model.Availability, opStatus model.OpStatus, owner string, expOffsetMs int64, steps ...model.Step) string {
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, av, "op1")
	if owner != "" {
		st.LeaseOwner, st.LeaseEpoch, st.LeaseRunID = owner, 4, "5/1"
		st.LeaseExpiresAt = statusTestNow.UnixMilli() + expOffsetMs
	}
	e.put(st, statusTestOp(pk, "op1", opStatus))
	for _, s := range steps {
		e.put(s)
	}
	return pk
}

func realCancelOver(e *statusEnv) *Canceller { return NewCanceller(e.st, NewStoreCancelLease(e.st)) }

// assertClosed: the service is free, the op is CANCELLED, the generation did not move.
func assertClosed(t *testing.T, e *statusEnv, pk string) {
	t.Helper()
	st, _ := e.st.GetState(t.Context(), pk)
	if st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.LeaseRunID != "" || st.LeaseExpiresAt != 0 || st.Generation != 7 {
		t.Fatalf("state %+v", st)
	}
	if op, _ := e.st.GetOp(t.Context(), pk, "op1"); op.Status != model.OpCancelled || op.Phase != model.PhaseDone {
		t.Fatalf("op %+v", op)
	}
}

// assertUntouched: the refusal left availability, activeOperationId, generation
// and the op as they were, and gave the turn back (the previous lease, expired,
// is in place; only the epoch moved).
func assertUntouched(t *testing.T, e *statusEnv, pk string, av model.Availability, opStatus model.OpStatus, owner string) {
	t.Helper()
	st, _ := e.st.GetState(t.Context(), pk)
	if st.Availability != av || st.ActiveOperationID != "op1" || st.Generation != 7 {
		t.Fatalf("availability/op/generation changed: %+v", st)
	}
	if st.LeaseOwner != owner {
		t.Fatalf("lease owner %q, want %q (the turn was not given back): %+v", st.LeaseOwner, owner, st)
	}
	if owner != "" && st.LeaseExpiresAt >= statusTestNow.UnixMilli() {
		t.Fatalf("a returned lease must still be expired: %+v", st)
	}
	if owner == "" && (st.LeaseRunID != "" || st.LeaseExpiresAt != 0) {
		t.Fatalf("lease attributes left behind: %+v", st)
	}
	if op, _ := e.st.GetOp(t.Context(), pk, "op1"); op.Status != opStatus || op.Revision != 1 {
		t.Fatalf("op changed: %+v", op)
	}
}

func TestCancelRealLeaseBusyWithExpiredLease(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSeed(e, model.AvailabilityBusy, model.OpRunning, "run-old", -1000)
	if _, err := realCancelOver(e).Cancel(t.Context(), cancelReq("wrong package")); err != nil {
		t.Fatal(err)
	}
	assertClosed(t, e, pk)
}

func TestCancelRealLeaseBlocked(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		owner string
		exp   int64
	}{"expired lease": {"run-old", -1000}, "no lease": {"", 0}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newStatusEnv(t)
			pk := cancelSeed(e, model.AvailabilityBlocked, model.OpBlocked, tc.owner, tc.exp,
				statusTestStep(statusTestPK("orders", "prod"), "op1", 1, model.StepPreflight, model.StepConfirmed))
			if _, err := realCancelOver(e).Cancel(t.Context(), cancelReq("never started")); err != nil {
				t.Fatal(err)
			}
			assertClosed(t, e, pk)
		})
	}
}

func TestCancelRealLeaseAvailableWithOpenOpWithoutEffects(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSeed(e, model.AvailabilityAvailable, model.OpPending, "", 0)
	if _, err := realCancelOver(e).Cancel(t.Context(), cancelReq("stale op")); err != nil {
		t.Fatal(err)
	}
	assertClosed(t, e, pk)
}

func TestCancelRealLeaseRefusesLiveLeaseOfAnother(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSeed(e, model.AvailabilityBusy, model.OpRunning, "run-live", 60_000)
	before, _ := e.st.GetState(t.Context(), pk)
	_, err := realCancelOver(e).Cancel(t.Context(), cancelReq("let me in"))
	var busy *CancelBusyError
	if !errors.Is(err, ErrCancelBusy) || !errors.As(err, &busy) || busy.Owner != "run-live" {
		t.Fatalf("err=%v", err)
	}
	if after, _ := e.st.GetState(t.Context(), pk); after != before {
		t.Fatalf("the live deploy was disturbed: %+v", after)
	}
}

// TestCancelRealLeaseRefusalsReturnTheTurn: every refusal after taking the turn
// leaves the service as it was, with the lease given back.
func TestCancelRealLeaseRefusalsReturnTheTurn(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	for name, tc := range map[string]struct {
		av     model.Availability
		opSt   model.OpStatus
		owner  string
		exp    int64
		steps  []model.Step
		wantIs error
	}{
		"BUSY, op with effects": {model.AvailabilityBusy, model.OpRunning, "run-old", -1000,
			[]model.Step{statusTestStep(pk, "op1", 1, model.StepUpdateCode, model.StepIntent)}, ErrCannotCancel},
		"BLOCKED, op with effects": {model.AvailabilityBlocked, model.OpBlocked, "run-old", -1000,
			[]model.Step{statusTestStep(pk, "op1", 1, model.StepUpdateAlias, model.StepUnknown)}, ErrCannotCancel},
		"AVAILABLE, op with effects": {model.AvailabilityAvailable, model.OpPending, "", 0,
			[]model.Step{statusTestStep(pk, "op1", 1, model.StepPublishVersion, model.StepConfirmed)}, ErrCannotCancel},
		"BUSY, rolling back": {model.AvailabilityBusy, model.OpRollingBack, "run-old", -1000, nil, ErrCannotCancel},
		"BUSY, final op":     {model.AvailabilityBusy, model.OpSucceeded, "run-old", -1000, nil, ErrNothingToCancel},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newStatusEnv(t)
			cancelSeed(e, tc.av, tc.opSt, tc.owner, tc.exp, tc.steps...)
			if _, err := realCancelOver(e).Cancel(t.Context(), cancelReq("oops")); !errors.Is(err, tc.wantIs) {
				t.Fatalf("err=%v", err)
			}
			assertUntouched(t, e, pk, tc.av, tc.opSt, tc.owner)
		})
	}
}

func TestCancelRealLeaseNoOpenOperationTakesNoTurn(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""))
	before, _ := e.st.GetState(t.Context(), pk)
	if _, err := realCancelOver(e).Cancel(t.Context(), cancelReq("x")); !errors.Is(err, ErrNothingToCancel) {
		t.Fatalf("err=%v", err)
	}
	if after, _ := e.st.GetState(t.Context(), pk); after != before {
		t.Fatalf("state changed: %+v", after)
	}
}

// cancelHooks wraps the store to fail or disturb cancel after it holds the turn.
type cancelHooks struct {
	*store.Store
	listSteps func(ctx context.Context) error
	transact  func(ctx context.Context) error
}

func (h cancelHooks) ListSteps(ctx context.Context, pk, op string) ([]model.Step, error) {
	if h.listSteps != nil {
		if err := h.listSteps(ctx); err != nil {
			return nil, err
		}
	}
	return h.Store.ListSteps(ctx, pk, op)
}

func (h cancelHooks) Transact(ctx context.Context, ws ...store.Write) error {
	if h.transact != nil {
		if err := h.transact(ctx); err != nil {
			return err
		}
	}
	return h.Store.Transact(ctx, ws...)
}

// ctxLease fails Release when its context is done, like a real DynamoDB client.
type ctxLease struct{ *StoreCancelLease }

func (l ctxLease) Release(ctx context.Context, pk string, f store.Fence) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return l.StoreCancelLease.Release(ctx, pk, f)
}

// TestCancelRealLeaseReturnsTheTurnWhenContextIsCancelled: the context ends
// while cancel holds the turn (the usual way of dying); the turn is still given
// back, with a context that survives the cancellation.
func TestCancelRealLeaseReturnsTheTurnWhenContextIsCancelled(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSeed(e, model.AvailabilityBlocked, model.OpBlocked, "run-old", -1000)
	ctx, cancel := context.WithCancel(t.Context())
	h := cancelHooks{Store: e.st, listSteps: func(context.Context) error { cancel(); return context.Canceled }}
	_, err := NewCanceller(h, ctxLease{NewStoreCancelLease(e.st)}).Cancel(ctx, cancelReq("x"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	assertUntouched(t, e, pk, model.AvailabilityBlocked, model.OpBlocked, "run-old")
}

// TestCancelRealLeaseReturnsTheTurnWhenTheCloseFails covers a failed close
// transaction (plain error and a lost race on the op).
func TestCancelRealLeaseReturnsTheTurnWhenTheCloseFails(t *testing.T) {
	t.Parallel()
	boom := errors.New("dynamodb unavailable")
	e := newStatusEnv(t)
	pk := cancelSeed(e, model.AvailabilityBusy, model.OpRunning, "run-old", -1000)
	h := cancelHooks{Store: e.st, transact: func(context.Context) error { return boom }}
	if _, err := NewCanceller(h, NewStoreCancelLease(e.st)).Cancel(t.Context(), cancelReq("x")); !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
	assertUntouched(t, e, pk, model.AvailabilityBusy, model.OpRunning, "run-old")

	e2 := newStatusEnv(t)
	pk2 := cancelSeed(e2, model.AvailabilityBusy, model.OpRunning, "run-old", -1000)
	h2 := cancelHooks{Store: e2.st, transact: func(ctx context.Context) error {
		// the op moves between the read and the close
		return e2.st.Do(ctx, store.UpdateRow(model.Key{PK: pk2, SK: model.OpSK("op1")}, 1, []store.Change{store.Set("phase", model.PhaseDone)}))
	}}
	if _, err := NewCanceller(h2, NewStoreCancelLease(e2.st)).Cancel(t.Context(), cancelReq("x")); !errors.Is(err, ErrCancelConflict) {
		t.Fatalf("err=%v", err)
	}
	st, _ := e2.st.GetState(t.Context(), pk2)
	if st.Availability != model.AvailabilityBusy || st.ActiveOperationID != "op1" || st.LeaseOwner != "run-old" {
		t.Fatalf("state %+v", st)
	}
}

// lostAckLease takes the turn for real and then loses the answer once: the write landed and Acquire says its result is
// unknown. The next Acquire is the real one.
type lostAckLease struct {
	*StoreCancelLease
	lost bool
}

func (l *lostAckLease) Acquire(ctx context.Context, pk, owner, runID string) (store.Fence, error) {
	f, err := l.StoreCancelLease.Acquire(ctx, pk, owner, runID)
	if err != nil || l.lost {
		return f, err
	}
	l.lost = true
	return store.Fence{}, fmt.Errorf("transact: %w", store.ErrResultUnknown)
}

// TestCancelAcquireOfUnknownResultReturnsTheTurnWhenItIsOurs: the turn was taken and the answer was lost, so nobody
// holds its fence. Cancel reads STATE back, sees its own lease and gives it back; the service does not stay held for the
// 5 minutes of the lease. (The previous owner is not known any more, so the lease attributes are removed.)
func TestCancelAcquireOfUnknownResultReturnsTheTurnWhenItIsOurs(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSeed(e, model.AvailabilityBlocked, model.OpBlocked, "run-old", -1000)
	_, err := NewCanceller(e.st, &lostAckLease{StoreCancelLease: NewStoreCancelLease(e.st)}).Cancel(t.Context(), cancelReq("x"))
	if !errors.Is(err, store.ErrResultUnknown) {
		t.Fatalf("err=%v, want the unknown result", err)
	}
	assertUntouched(t, e, pk, model.AvailabilityBlocked, model.OpBlocked, "")
}

// TestCancelAcquireOfUnknownResultLeavesAnotherOwnersLeaseAlone: the lease STATE shows is someone else's, so there is no
// turn of ours to give back and nothing is written.
func TestCancelAcquireOfUnknownResultLeavesAnotherOwnersLeaseAlone(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSeed(e, model.AvailabilityBusy, model.OpRunning, "run-other", 60_000)
	l := unknownLease{}
	_, err := NewCanceller(e.st, &l).Cancel(t.Context(), cancelReq("x"))
	if !errors.Is(err, store.ErrResultUnknown) || l.acquires != 1 || l.releases != 0 {
		t.Fatalf("err=%v acquires=%d releases=%d", err, l.acquires, l.releases)
	}
	if st, _ := e.st.GetState(t.Context(), pk); st.LeaseOwner != "run-other" {
		t.Fatalf("the lease of the other owner changed: %+v", st)
	}
}

// unknownLease answers every Acquire with an unknown result and counts the calls.
type unknownLease struct{ acquires, releases int }

func (l *unknownLease) Acquire(context.Context, string, string, string) (store.Fence, error) {
	l.acquires++
	return store.Fence{}, store.ErrResultUnknown
}

func (l *unknownLease) Release(context.Context, string, store.Fence) error {
	l.releases++
	return nil
}

// TestCancelReturnsTheTurnWhenItPanics: the turn is given back by a guarded defer, so a panic while cancel holds it does
// not leave the service held until the lease expires.
func TestCancelReturnsTheTurnWhenItPanics(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSeed(e, model.AvailabilityBlocked, model.OpBlocked, "run-old", -1000)
	h := cancelHooks{Store: e.st, listSteps: func(context.Context) error { panic("boom") }}
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Fatalf("recovered %v, want the panic to propagate", r)
			}
		}()
		_, _ = NewCanceller(h, NewStoreCancelLease(e.st)).Cancel(t.Context(), cancelReq("x"))
	}()
	assertUntouched(t, e, pk, model.AvailabilityBlocked, model.OpBlocked, "run-old")
}
