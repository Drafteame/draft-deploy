//go:build faultinject

package store

import (
	"errors"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// injectedStore returns a Store over the fake wrapped by B2's Injector.
func injectedStore(t *testing.T, rules ...fakeddb.Rule) (*Store, *fakeddb.Injector) {
	t.Helper()
	inj := fakeddb.NewInjector(rules...)
	db := &guardDB{t: t, inner: fakeddb.WrapDynamoDB(inj, fakeddb.NewDynamoDB(testTable))}
	s, err := New(db, testTable, WithClock(func() time.Time { return testNow }))
	if err != nil {
		t.Fatal(err)
	}
	return s, inj
}

// TestInjectedLostResponseIsAnOwnWrite uses B2's LostResponse: the call is
// applied and the caller gets an ambiguous timeout. The retry must succeed once.
func TestInjectedLostResponseIsAnOwnWrite(t *testing.T) {
	t.Parallel()
	t.Run("update row", func(t *testing.T) {
		t.Parallel()
		s, inj := injectedStore(t)
		mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))
		inj.Add(fakeddb.Rule{Op: "UpdateItem", Call: 1, Kind: fakeddb.LostResponse})
		w := UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpRunning)})
		err := s.Do(t.Context(), w)
		if !errors.Is(err, fakeddb.ErrLostResponse) {
			t.Fatalf("first call = %v, want the lost response", err)
		}
		if errors.Is(err, ErrConditionFailed) {
			t.Fatal("a lost response is transient, not a condition failure")
		}
		if err := s.Do(t.Context(), w); err != nil {
			t.Fatalf("retry = %v, want nil (own write)", err)
		}
		if op := mustGetOp(t, s, "op-X"); op.Revision != 2 || op.Status != model.OpRunning {
			t.Fatalf("op = %+v, want revision incremented once", op)
		}
	})
	t.Run("transaction", func(t *testing.T) {
		t.Parallel()
		s, inj := injectedStore(t)
		mustDo(t, s, Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, LeaseEpoch: 3}))
		inj.Add(fakeddb.Rule{Op: "TransactWriteItems", Call: 1, Kind: fakeddb.LostResponse})
		txn := []Write{
			UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", int64(4))}),
			Create(testOp("op-X", 1, model.OpPending)),
		}
		if err := s.Transact(t.Context(), txn...); !errors.Is(err, fakeddb.ErrLostResponse) {
			t.Fatalf("first call = %v, want the lost response", err)
		}
		if err := s.Transact(t.Context(), txn...); err != nil {
			t.Fatalf("retry = %v, want nil (own transaction)", err)
		}
		if st := mustGetState(t, s); st.LeaseOwner != "exec-2" || st.LeaseEpoch != 4 {
			t.Fatalf("state = %+v", st)
		}
	})
}

// TestInjectedFailuresThatDoNotApplyAreRetriedNormally: throttling and 5xx never
// reach the table, so the retry applies the write for the first time.
func TestInjectedFailuresThatDoNotApplyAreRetriedNormally(t *testing.T) {
	t.Parallel()
	for _, kind := range []fakeddb.Kind{fakeddb.Throttle, fakeddb.Timeout, fakeddb.ServerError} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			s, inj := injectedStore(t)
			mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))
			inj.Add(fakeddb.Rule{Op: "UpdateItem", Call: 1, Kind: kind})
			w := UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpRunning)})
			err := s.Do(t.Context(), w)
			if err == nil || errors.Is(err, ErrConditionFailed) {
				t.Fatalf("first call = %v, want a transient error", err)
			}
			if got := mustGetOp(t, s, "op-X"); got.Revision != 1 {
				t.Fatalf("the failed call changed the row: %+v", got)
			}
			mustDo(t, s, w)
			if got := mustGetOp(t, s, "op-X"); got.Revision != 2 {
				t.Fatalf("revision = %d, want 2", got.Revision)
			}
		})
	}
}
