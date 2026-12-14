package store

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// seedOpen seeds a STATE with an open operation and the given availability and
// previous lease (owner "" means none).
func seedOpen(t *testing.T, s *Store, av model.Availability, owner, runID string, exp int64) {
	t.Helper()
	mustDo(t, s, Create(model.State{
		Key: model.Key{PK: testPK, SK: model.SKState}, Availability: av, Generation: 4,
		ActiveOperationID: "op1", LeaseOwner: owner, LeaseRunID: runID, LeaseExpiresAt: exp, LeaseEpoch: 7,
	}))
}

func getState(t *testing.T, s *Store) model.State {
	t.Helper()
	st, err := s.GetState(t.Context(), testPK)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// TestTakeTurnKeepsAvailabilityAndOp: for every state a cancel can start from,
// taking the turn bumps the epoch and writes lease*, and nothing else.
func TestTakeTurnKeepsAvailabilityAndOp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		av    model.Availability
		owner string
	}{
		{"BUSY with an expired lease", model.AvailabilityBusy, "old/1/x"},
		{"BLOCKED with an expired lease", model.AvailabilityBlocked, "old/1/x"},
		{"AVAILABLE with an open op and no owner", model.AvailabilityAvailable, ""},
		{"BUSY with no owner", model.AvailabilityBusy, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newLeaseStore(t)
			seedOpen(t, s, tc.av, tc.owner, "old/1", testNow.UnixMilli()-1000)
			o := ownerN(t, 1)
			l, err := s.TakeTurn(t.Context(), testPK, o)
			if err != nil {
				t.Fatal(err)
			}
			st := getState(t, s)
			if st.Availability != tc.av || st.ActiveOperationID != "op1" || st.Generation != 4 {
				t.Fatalf("availability/op/generation changed: %+v", st)
			}
			if st.LeaseOwner != o.Name || st.LeaseRunID != o.RunID || st.LeaseEpoch != 8 || l.Epoch != 8 {
				t.Fatalf("turn not taken: %+v lease epoch %d", st, l.Epoch)
			}
			if st.LeaseExpiresAt != testNow.UnixMilli()+LeaseDuration.Milliseconds() {
				t.Fatalf("expiry %d", st.LeaseExpiresAt)
			}
		})
	}
}

// TestTakeTurnRefusesLiveLease: another process holds a live lease; nothing is written.
func TestTakeTurnRefusesLiveLease(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedOpen(t, s, model.AvailabilityBusy, "old/1/x", "old/1", testNow.UnixMilli()+60_000)
	before := getState(t, s)
	_, err := s.TakeTurn(t.Context(), testPK, ownerN(t, 1))
	if !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err=%v", err)
	}
	if cur, ok := CurrentState(err); !ok || cur.LeaseOwner != "old/1/x" {
		t.Fatalf("current %+v ok=%v", cur, ok)
	}
	if got := getState(t, s); got != before {
		t.Fatalf("state changed: %+v", got)
	}
}

func TestTakeTurnNeedsAnOpenOperation(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 1, 0)
	if _, err := s.TakeTurn(t.Context(), testPK, ownerN(t, 1)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err=%v", err)
	}
}

// TestTakeTurnLosesToARaceOnAvailability: STATE moved between the read and the
// write (the op was closed); the write is refused and nothing changes.
func TestTakeTurnLosesToARaceOnAvailability(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedOpen(t, s, model.AvailabilityBusy, "old/1/x", "old/1", testNow.UnixMilli()-1000)
	seen := getState(t, s)
	w, _, err := s.TakeTurnWrite(seen, ownerN(t, 1))
	if err != nil {
		t.Fatal(err)
	}
	mustDo(t, s, UpdateState(testPK, Fence{Owner: seen.LeaseOwner, Epoch: seen.LeaseEpoch}, []Change{
		Set(attrAvailability, model.AvailabilityBlocked),
	}))
	if err := s.Do(t.Context(), w); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err=%v", err)
	}
	if st := getState(t, s); st.Availability != model.AvailabilityBlocked || st.LeaseOwner != "old/1/x" {
		t.Fatalf("state %+v", st)
	}
}

// TestTwoTakeTurnsOneWins: two commands read the same row; only one takes it.
func TestTwoTakeTurnsOneWins(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedOpen(t, s, model.AvailabilityBlocked, "old/1/x", "old/1", testNow.UnixMilli()-1000)
	seen := getState(t, s)
	w1, _, _ := s.TakeTurnWrite(seen, ownerN(t, 1))
	w2, _, _ := s.TakeTurnWrite(seen, ownerN(t, 2))
	mustDo(t, s, w1)
	if err := s.Do(t.Context(), w2); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("second err=%v", err)
	}
}

// TestReturnTurnPutsBackOnlyLease: giving the turn back restores the previous
// lease attributes (still expired) and never touches availability, generation or
// activeOperationId; the epoch stays at the new turn so the old process stays fenced.
func TestReturnTurnPutsBackOnlyLease(t *testing.T) {
	t.Parallel()
	for _, av := range []model.Availability{model.AvailabilityBusy, model.AvailabilityBlocked} {
		t.Run(string(av), func(t *testing.T) {
			t.Parallel()
			s, _ := newLeaseStore(t)
			exp := testNow.UnixMilli() - 1000
			seedOpen(t, s, av, "old/1/x", "old/1", exp)
			l, err := s.TakeTurn(t.Context(), testPK, ownerN(t, 1))
			if err != nil {
				t.Fatal(err)
			}
			if err := l.ReturnTurn(t.Context()); err != nil {
				t.Fatal(err)
			}
			st := getState(t, s)
			if st.Availability != av || st.ActiveOperationID != "op1" || st.Generation != 4 {
				t.Fatalf("availability/op/generation changed: %+v", st)
			}
			if st.LeaseOwner != "old/1/x" || st.LeaseRunID != "old/1" || st.LeaseExpiresAt != exp || st.LeaseEpoch != 8 {
				t.Fatalf("lease not put back: %+v", st)
			}
			if err := l.GuardWrite(); !errors.Is(err, ErrLeaseExpired) {
				t.Fatalf("a returned lease must be unusable: %v", err)
			}
		})
	}
}

func TestReturnTurnRemovesLeaseWhenThereWasNone(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedOpen(t, s, model.AvailabilityAvailable, "", "", 0)
	l, err := s.TakeTurn(t.Context(), testPK, ownerN(t, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ReturnTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	st := getState(t, s)
	if st.LeaseOwner != "" || st.LeaseRunID != "" || st.LeaseExpiresAt != 0 {
		t.Fatalf("lease attributes left: %+v", st)
	}
	if st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "op1" || st.LeaseEpoch != 8 {
		t.Fatalf("state %+v", st)
	}
}

// TestReturnTurnAfterLosingTheTurn: somebody took over meanwhile; the return is
// refused with ErrLeaseLost and writes nothing.
func TestReturnTurnAfterLosingTheTurn(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedOpen(t, s, model.AvailabilityBusy, "old/1/x", "old/1", testNow.UnixMilli()-1000)
	l, err := s.TakeTurn(t.Context(), testPK, ownerN(t, 1))
	if err != nil {
		t.Fatal(err)
	}
	next := expireAndTakeOver(t, s, clock, ownerN(t, 2))
	before := getState(t, s)
	if err := l.ReturnTurn(t.Context()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("err=%v", err)
	}
	if got := getState(t, s); got != before || got.LeaseOwner != next.Owner {
		t.Fatalf("state changed: %+v", got)
	}
}

// TestYieldDropsOnlyTheLeaseAndIsFenced: the holder lets go and STATE keeps BUSY, the operation, the
// generation and the epoch; a lease that is not the current one cannot do it.
func TestYieldDropsOnlyTheLeaseAndIsFenced(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 1, 0)
	old := mustAcquire(t, s, ownerN(t, 1), 1, "op1")
	before := getState(t, s)
	// A holder that was replaced cannot yield the new holder's reservation.
	expireAndTakeOver(t, s, clock, ownerN(t, 2))
	if err := old.Yield(t.Context()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale Yield err = %v, want ErrLeaseLost", err)
	}
	cur := getState(t, s)
	if cur.LeaseOwner != ownerN(t, 2).Name {
		t.Fatalf("a stale lease touched STATE: %+v", cur)
	}

	s2, _ := newLeaseStore(t)
	seedAvailable(t, s2, 1, 0)
	l := mustAcquire(t, s2, ownerN(t, 1), 1, "op1")
	before = getState(t, s2)
	if err := l.Yield(t.Context()); err != nil {
		t.Fatal(err)
	}
	st := getState(t, s2)
	if st.LeaseOwner != "" || st.LeaseRunID != "" || st.LeaseExpiresAt != 0 {
		t.Fatalf("the lease is still there: %+v", st)
	}
	if st.Availability != model.AvailabilityBusy || st.ActiveOperationID != "op1" || st.Generation != before.Generation || st.LeaseEpoch != before.LeaseEpoch {
		t.Fatalf("Yield changed more than the lease: before %+v after %+v", before, st)
	}
}
