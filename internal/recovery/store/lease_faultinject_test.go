//go:build faultinject

package store

import (
	"errors"
	"testing"

	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// TestInjectedLostResponseOnLease uses B2's LostResponse on the lease writes:
// the call is applied and the caller gets an ambiguous timeout; the retry must
// leave the lease intact and the epoch raised once.
func TestInjectedLostResponseOnLease(t *testing.T) {
	t.Parallel()
	t.Run("renew", func(t *testing.T) {
		t.Parallel()
		s, inj := injectedStore(t)
		seedAvailable(t, s, 12, 3)
		l := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
		// Call counts per operation: the acquire was UpdateItem 1, the renewal is 2.
		inj.Add(fakeddb.Rule{Op: "UpdateItem", Call: 2, Kind: fakeddb.LostResponse})
		if err := l.Renew(t.Context()); !errors.Is(err, fakeddb.ErrLostResponse) {
			t.Fatalf("first renewal = %v, want the lost response", err)
		}
		if err := l.Guard(); err != nil {
			t.Fatalf("a lost response must not mark the lease lost: %v", err)
		}
		if err := l.Renew(t.Context()); err != nil {
			t.Fatalf("retry = %v", err)
		}
		if st := mustGetState(t, s); st.LeaseEpoch != 4 || st.LeaseOwner != l.Owner {
			t.Fatalf("state = %+v", st)
		}
	})
	t.Run("acquire", func(t *testing.T) {
		t.Parallel()
		s, inj := injectedStore(t)
		seedAvailable(t, s, 12, 3)
		o := ownerN(t, 1)
		inj.Add(fakeddb.Rule{Op: "UpdateItem", Call: 1, Kind: fakeddb.LostResponse})
		if _, err := s.Acquire(t.Context(), testPK, o, 12, "op-A"); !errors.Is(err, fakeddb.ErrLostResponse) {
			t.Fatalf("first acquire = %v, want the lost response", err)
		}
		l, err := s.Acquire(t.Context(), testPK, o, 12, "op-A")
		if err != nil || l.Epoch != 4 {
			t.Fatalf("retry = %+v, %v; want epoch 4", l, err)
		}
	})
	t.Run("acquire in a transaction", func(t *testing.T) {
		t.Parallel()
		s, inj := injectedStore(t)
		seedAvailable(t, s, 12, 3)
		seen := mustGetState(t, s)
		w, _, err := s.AcquireWrite(seen, ownerN(t, 1), 12, "op-A")
		if err != nil {
			t.Fatal(err)
		}
		op := Create(testOp("op-A", 1, "PENDING"))
		inj.Add(fakeddb.Rule{Op: "TransactWriteItems", Call: 1, Kind: fakeddb.LostResponse})
		if err := s.Transact(t.Context(), w, op); !errors.Is(err, fakeddb.ErrLostResponse) {
			t.Fatalf("first = %v", err)
		}
		if err := s.Transact(t.Context(), w, op); err != nil {
			t.Fatalf("retry of the same transaction = %v, want nil (own)", err)
		}
		if st := mustGetState(t, s); st.LeaseEpoch != 4 {
			t.Fatalf("state = %+v", st)
		}
	})
}
