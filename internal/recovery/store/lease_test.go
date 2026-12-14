package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// leaseClock is an injectable, movable clock: no test sleeps.
type leaseClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *leaseClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *leaseClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newLeaseStore returns a Store over the guarded fake with a movable clock.
func newLeaseStore(t *testing.T) (*Store, *leaseClock) {
	t.Helper()
	clock := &leaseClock{t: testNow}
	g := &guardDB{t: t, inner: fakeddb.NewDynamoDB(testTable)}
	s, err := New(g, testTable, WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	return s, clock
}

func seedAvailable(t *testing.T, s *Store, generation, epoch int64) {
	t.Helper()
	mustDo(t, s, Create(model.State{
		Key:          model.Key{PK: testPK, SK: model.SKState},
		Availability: model.AvailabilityAvailable,
		Generation:   generation,
		LeaseEpoch:   epoch,
	}))
}

func ownerN(t *testing.T, n int) Owner {
	t.Helper()
	o, err := NewOwner(int64(4800+n), 1, "exec-"+string(rune('a'+n)))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func mustAcquire(t *testing.T, s *Store, o Owner, base int64, op string) *Lease {
	t.Helper()
	l, err := s.Acquire(t.Context(), testPK, o, base, op)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	return l
}

// expireAndTakeOver moves the clock past the lease and takes it over.
func expireAndTakeOver(t *testing.T, s *Store, clock *leaseClock, o Owner) *Lease {
	t.Helper()
	clock.Advance(LeaseDuration + time.Second)
	l, err := s.TakeOver(t.Context(), testPK, o)
	if err != nil {
		t.Fatalf("TakeOver: %v", err)
	}
	return l
}

// race runs the functions at the same time, released by a barrier.
func race(fns ...func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fn()
		}()
	}
	close(start)
	wg.Wait()
}

// TestTwoDeploysOneLease (CH-01.3, CH-04.1): two deploys read AVAILABLE and write
// "BUSY if still AVAILABLE": one gets in; the other gets ErrConditionFailed with
// the row of the run that holds the lease.
func TestTwoDeploysOneLease(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"write form, both read before either writes", "Acquire"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, _ := newLeaseStore(t)
			seedAvailable(t, s, 12, 3)
			owners := []Owner{ownerN(t, 1), ownerN(t, 2)}
			seen, err := s.GetState(t.Context(), testPK)
			if err != nil {
				t.Fatal(err)
			}
			leases := make([]*Lease, 2)
			errs := make([]error, 2)
			var fns []func()
			for i := range owners {
				fns = append(fns, func() {
					if mode == "Acquire" {
						leases[i], errs[i] = s.Acquire(t.Context(), testPK, owners[i], 12, "op-"+owners[i].Name)
						return
					}
					w, l, err := s.AcquireWrite(seen, owners[i], 12, "op-"+owners[i].Name)
					if err == nil {
						err = s.Do(t.Context(), w)
					}
					leases[i], errs[i] = l, err
				})
			}
			race(fns...)

			win, lose := 0, 1
			if errs[0] != nil {
				win, lose = 1, 0
			}
			if errs[win] != nil {
				t.Fatalf("neither deploy got the lease: %v / %v", errs[0], errs[1])
			}
			if !errors.Is(errs[lose], ErrConditionFailed) {
				t.Fatalf("loser err = %v, want ErrConditionFailed", errs[lose])
			}
			cur, ok := CurrentState(errs[lose])
			if !ok {
				t.Fatalf("loser error carries no STATE row: %v", errs[lose])
			}
			if cur.LeaseRunID != owners[win].RunID || cur.LeaseOwner != owners[win].Name || cur.Availability != model.AvailabilityBusy {
				t.Fatalf("row in the error = %+v, want the winner's run %s", cur, owners[win].RunID)
			}
			st := mustGetState(t, s)
			if st.LeaseOwner != owners[win].Name || st.LeaseEpoch != 4 || st.ActiveOperationID != "op-"+owners[win].Name {
				t.Fatalf("state = %+v, want winner's owner, epoch 4 (3+1, once)", st)
			}
			if leases[win].Epoch != 4 {
				t.Fatalf("winner lease epoch = %d, want 4", leases[win].Epoch)
			}
		})
	}
}

// TestAcquireRejectsStaleGeneration (CH-04.2, CH-01.4): another deploy closed
// since the plan was built.
func TestAcquireRejectsStaleGeneration(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 13, 3)
	_, err := s.Acquire(t.Context(), testPK, ownerN(t, 1), 12, "op-A")
	if !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("err = %v, want ErrConditionFailed", err)
	}
	if st := mustGetState(t, s); st.Availability != model.AvailabilityAvailable || st.LeaseEpoch != 3 || st.LeaseOwner != "" {
		t.Fatalf("a rejected acquire changed the row: %+v", st)
	}
}

// TestAcquireRejectsBusyBlockedAndMissing: only AVAILABLE can be acquired.
func TestAcquireRejectsBusyBlockedAndMissing(t *testing.T) {
	t.Parallel()
	for _, av := range []model.Availability{model.AvailabilityBusy, model.AvailabilityBlocked} {
		t.Run(string(av), func(t *testing.T) {
			t.Parallel()
			s, _ := newLeaseStore(t)
			mustDo(t, s, Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: av, Generation: 12, LeaseEpoch: 3, LeaseOwner: "other", LeaseRunID: "1/1"}))
			_, err := s.Acquire(t.Context(), testPK, ownerN(t, 1), 12, "op-A")
			if !errors.Is(err, ErrConditionFailed) {
				t.Fatalf("err = %v, want ErrConditionFailed", err)
			}
			if st := mustGetState(t, s); st.LeaseOwner != "other" || st.LeaseEpoch != 3 {
				t.Fatalf("a rejected acquire changed the row: %+v", st)
			}
		})
	}
	t.Run("no STATE", func(t *testing.T) {
		t.Parallel()
		s, _ := newLeaseStore(t)
		if _, err := s.Acquire(t.Context(), testPK, ownerN(t, 1), 0, "op-A"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound (creating STATE is S6's job)", err)
		}
	})
}

// TestAcquireWriteInOneTransaction (rule 2): the acquire and the OP are one
// transaction; if the acquire loses, the OP is not created.
func TestAcquireWriteInOneTransaction(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	seen := mustGetState(t, s)
	a, b := ownerN(t, 1), ownerN(t, 2)
	wa, la, err := s.AcquireWrite(seen, a, 12, "op-A")
	if err != nil {
		t.Fatal(err)
	}
	wb, _, err := s.AcquireWrite(seen, b, 12, "op-B")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Transact(t.Context(), wa, Create(testOp("op-A", 1, model.OpPending))); err != nil {
		t.Fatalf("first transaction: %v", err)
	}
	err = s.Transact(t.Context(), wb, Create(testOp("op-B", 1, model.OpPending)))
	if !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("second transaction err = %v, want ErrTransactionCanceled", err)
	}
	cur, ok := CurrentState(err)
	if !ok || cur.LeaseRunID != a.RunID {
		t.Fatalf("current state in the error = %+v, %v; want run %s", cur, ok, a.RunID)
	}
	if _, err := s.GetOp(t.Context(), testPK, "op-B"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("op-B exists although its transaction was canceled: %v", err)
	}
	if err := la.Guard(); err != nil {
		t.Fatalf("the winner's lease should be valid: %v", err)
	}
}

func TestAcquireValidatesInput(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	seen := mustGetState(t, s)
	if _, _, err := s.AcquireWrite(seen, Owner{}, 12, "op"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("empty owner: %v", err)
	}
	if _, _, err := s.AcquireWrite(model.State{}, ownerN(t, 1), 12, "op"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("no key: %v", err)
	}
	same := seen
	same.LeaseOwner = ownerN(t, 1).Name
	if _, _, err := s.AcquireWrite(same, ownerN(t, 1), 12, "op"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("same owner (identity would not change): %v", err)
	}
}

// TestStopsWritingUnder30s: a movable clock, no sleeping. The SPEC says "with
// less than 30 s left the process stops writing": at exactly 30 s it still can;
// one millisecond less and it cannot; expired is a different error.
func TestStopsWritingUnder30s(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	if got, want := l.ExpiresAt(), testNow.Add(LeaseDuration).UnixMilli(); got != want {
		t.Fatalf("ExpiresAt = %d, want now+5min = %d", got, want)
	}
	steps := []struct {
		name string
		at   time.Duration // since acquire
		want error
	}{
		{"just acquired", 0, nil},
		{"4m29s: 31 s left", 4*time.Minute + 29*time.Second, nil},
		{"4m30s: exactly 30 s left (not less than 30 s)", 4*time.Minute + 30*time.Second, nil},
		{"4m30.001s: 29.999 s left", 4*time.Minute + 30*time.Second + time.Millisecond, ErrLeaseTooShort},
		{"4m59s", 4*time.Minute + 59*time.Second, ErrLeaseTooShort},
		{"4m59.999s: 1 ms left", 5*time.Minute - time.Millisecond, ErrLeaseTooShort},
		{"5m: expired", 5 * time.Minute, ErrLeaseExpired},
		{"6m", 6 * time.Minute, ErrLeaseExpired},
	}
	for _, st := range steps {
		clock.t = testNow.Add(st.at)
		err := l.Guard()
		if st.want == nil {
			if err != nil {
				t.Errorf("%s: Guard = %v, want nil", st.name, err)
			}
			continue
		}
		if !errors.Is(err, st.want) {
			t.Errorf("%s: Guard = %v, want %v", st.name, err, st.want)
		}
		other := ErrLeaseExpired
		if st.want == ErrLeaseExpired {
			other = ErrLeaseTooShort
		}
		if errors.Is(err, other) {
			t.Errorf("%s: Guard = %v matches %v too; they must be distinguishable", st.name, err, other)
		}
	}

	// The 30 s margin protects AWS, not DynamoDB annotations: the fenced write
	// goes through (the fence in DynamoDB decides), even with the lease expired.
	if err := l.Transact(t.Context(), Create(testOp("op-A", 1, model.OpPending))); err != nil {
		t.Fatalf("Transact with a short or expired lease = %v, want nil (fence still holds)", err)
	}
	// A renewal puts it back in the safe zone.
	if err := l.Renew(t.Context()); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := l.Guard(); err != nil {
		t.Fatalf("after Renew: %v", err)
	}
	// GuardAt is the pure form.
	if err := l.GuardAt(clock.Now().Add(LeaseDuration - StopWritingUnder + time.Millisecond)); !errors.Is(err, ErrLeaseTooShort) {
		t.Fatalf("GuardAt = %v", err)
	}
}

func TestLeaseConstants(t *testing.T) {
	t.Parallel()
	if LeaseDuration != 5*time.Minute || RenewEvery != time.Minute || StopWritingUnder != 30*time.Second {
		t.Fatalf("constants = %v %v %v, want 5m 1m 30s (SPEC, CONTRACTS)", LeaseDuration, RenewEvery, StopWritingUnder)
	}
}

func TestRenewExtendsAndKeepsIdentity(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	clock.Advance(RenewEvery)
	if err := l.Renew(t.Context()); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	want := testNow.Add(RenewEvery + LeaseDuration).UnixMilli()
	st := mustGetState(t, s)
	if st.LeaseExpiresAt != want || l.ExpiresAt() != want {
		t.Fatalf("expiry in row %d, in lease %d, want %d", st.LeaseExpiresAt, l.ExpiresAt(), want)
	}
	if st.LeaseEpoch != 4 || st.LeaseOwner != l.Owner || st.Availability != model.AvailabilityBusy || st.ActiveOperationID != "op-A" {
		t.Fatalf("a renewal must only move the expiry: %+v", st)
	}
}

// TestRenewByReplacedOwnerFails: a renewal after a takeover is rejected
// (CH-04.4, order "takeover first"), the old process learns it lost the lease
// and stops, and the new owner's row is untouched.
func TestRenewByReplacedOwnerFails(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	old := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	next := expireAndTakeOver(t, s, clock, ownerN(t, 2))
	before := mustGetState(t, s)

	err := old.Renew(t.Context())
	if !errors.Is(err, ErrConditionFailed) || !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("late renewal = %v, want ErrConditionFailed and ErrLeaseLost", err)
	}
	if after := mustGetState(t, s); after != before {
		t.Fatalf("the late renewal changed the row: %+v -> %+v", before, after)
	}
	if err := old.Guard(); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Guard after losing the lease = %v, want ErrLeaseLost", err)
	}
	if err := next.Renew(t.Context()); err != nil {
		t.Fatalf("the new owner renews: %v", err)
	}
}

// TestTakeoverVsRenewal (CH-04.4), in both orders. Exactly one gets in.
func TestTakeoverVsRenewal(t *testing.T) {
	t.Parallel()
	t.Run("takeover first: the old renewal fails", func(t *testing.T) {
		t.Parallel()
		s, clock := newLeaseStore(t)
		seedAvailable(t, s, 12, 3)
		old := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
		seen := mustGetState(t, s)
		clock.Advance(LeaseDuration + time.Second)
		w, next, err := s.TakeOverWrite(seen, ownerN(t, 2))
		if err != nil {
			t.Fatal(err)
		}
		mustDo(t, s, w)
		if err := old.Renew(t.Context()); !errors.Is(err, ErrConditionFailed) {
			t.Fatalf("renewal = %v, want ErrConditionFailed", err)
		}
		if st := mustGetState(t, s); st.LeaseOwner != next.Owner || st.LeaseEpoch != 5 {
			t.Fatalf("state = %+v", st)
		}
	})
	t.Run("renewal first: the takeover fails", func(t *testing.T) {
		t.Parallel()
		s, clock := newLeaseStore(t)
		seedAvailable(t, s, 12, 3)
		old := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
		seen := mustGetState(t, s)
		clock.Advance(LeaseDuration - time.Second) // not expired yet when the renewal runs
		if err := old.Renew(t.Context()); err != nil {
			t.Fatal(err)
		}
		clock.Advance(2 * time.Second) // past the ORIGINAL expiry, inside the renewed one
		w, _, err := s.TakeOverWrite(seen, ownerN(t, 2))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Do(t.Context(), w); !errors.Is(err, ErrConditionFailed) {
			t.Fatalf("takeover = %v, want ErrConditionFailed", err)
		}
		if st := mustGetState(t, s); st.LeaseOwner != old.Owner || st.LeaseEpoch != 4 {
			t.Fatalf("state = %+v, want the renewed old lease", st)
		}
	})
	t.Run("simultaneous: one gets in", func(t *testing.T) {
		t.Parallel()
		s, clock := newLeaseStore(t)
		seedAvailable(t, s, 12, 3)
		old := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
		seen := mustGetState(t, s)
		clock.Advance(LeaseDuration - time.Second)
		// Built after the original expiry (the takeover is legitimate), but the
		// renewal races it.
		clock.Advance(2 * time.Second)
		w, next, err := s.TakeOverWrite(seen, ownerN(t, 2))
		if err != nil {
			t.Fatal(err)
		}
		var renewErr, takeErr error
		race(
			func() { renewErr = old.Renew(t.Context()) },
			func() { takeErr = s.Do(t.Context(), w) },
		)
		switch {
		case renewErr == nil && takeErr == nil:
			t.Fatal("both the renewal and the takeover got in")
		case renewErr != nil && takeErr != nil:
			t.Fatalf("neither got in: %v / %v", renewErr, takeErr)
		}
		st := mustGetState(t, s)
		if takeErr == nil && (st.LeaseOwner != next.Owner || st.LeaseEpoch != 5) {
			t.Fatalf("takeover won but state = %+v", st)
		}
		if renewErr == nil && (st.LeaseOwner != old.Owner || st.LeaseEpoch != 3+1) {
			t.Fatalf("renewal won but state = %+v", st)
		}
		if renewErr != nil && !errors.Is(renewErr, ErrConditionFailed) {
			t.Fatalf("losing renewal = %v", renewErr)
		}
		if takeErr != nil && !errors.Is(takeErr, ErrConditionFailed) {
			t.Fatalf("losing takeover = %v", takeErr)
		}
	})
}

// TestTwoTakeoversOneWins (CH-04.3): both read epoch N and write "N+1 if still N".
func TestTwoTakeoversOneWins(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	seen := mustGetState(t, s)
	clock.Advance(LeaseDuration + time.Second)

	owners := []Owner{ownerN(t, 2), ownerN(t, 3)}
	writes := make([]Write, 2)
	for i, o := range owners {
		w, _, err := s.TakeOverWrite(seen, o)
		if err != nil {
			t.Fatal(err)
		}
		writes[i] = w
	}
	errs := make([]error, 2)
	race(
		func() { errs[0] = s.Do(t.Context(), writes[0]) },
		func() { errs[1] = s.Do(t.Context(), writes[1]) },
	)
	win, lose := 0, 1
	if errs[0] != nil {
		win, lose = 1, 0
	}
	if errs[win] != nil || !errors.Is(errs[lose], ErrConditionFailed) {
		t.Fatalf("errs = %v / %v, want exactly one winner and ErrConditionFailed for the other", errs[0], errs[1])
	}
	st := mustGetState(t, s)
	if st.LeaseOwner != owners[win].Name || st.LeaseEpoch != 5 {
		t.Fatalf("state = %+v, want winner %s at epoch 5 (4+1, once)", st, owners[win].Name)
	}
	if cur, ok := CurrentState(errs[lose]); !ok || cur.LeaseOwner != owners[win].Name {
		t.Fatalf("loser's error must carry the winner's row, got %+v", cur)
	}
}

func TestTakeoverNeedsAnExpiredLease(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	old := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	clock.Advance(LeaseDuration - time.Second)
	if _, err := s.TakeOver(t.Context(), testPK, ownerN(t, 2)); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("takeover of a live lease = %v, want ErrConditionFailed", err)
	}
	clock.Advance(time.Second) // expiry == now: still not "less than now"
	if _, err := s.TakeOver(t.Context(), testPK, ownerN(t, 2)); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("takeover at the exact expiry = %v, want ErrConditionFailed", err)
	}
	if st := mustGetState(t, s); st.LeaseOwner != old.Owner || st.LeaseEpoch != 4 {
		t.Fatalf("a refused takeover changed the row: %+v", st)
	}
	clock.Advance(time.Millisecond)
	l, err := s.TakeOver(t.Context(), testPK, ownerN(t, 2))
	if err != nil {
		t.Fatalf("takeover after expiry: %v", err)
	}
	st := mustGetState(t, s)
	if l.Epoch != 5 || st.LeaseEpoch != 5 || st.LeaseOwner != l.Owner || st.LeaseRunID != ownerN(t, 2).RunID {
		t.Fatalf("lease %+v state %+v", l, st)
	}
	// What the takeover does not touch.
	if st.Availability != model.AvailabilityBusy || st.ActiveOperationID != "op-A" || st.Generation != 12 {
		t.Fatalf("takeover changed more than the lease: %+v", st)
	}
	if l.ExpiresAt() != clock.Now().Add(LeaseDuration).UnixMilli() {
		t.Fatalf("new expiry = %d", l.ExpiresAt())
	}
}

func TestTakeoverOfAFreeServiceIsRefused(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	clock.Advance(time.Hour)
	if _, err := s.TakeOver(t.Context(), testPK, ownerN(t, 1)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v, want ErrInvalidInput (nothing to take over)", err)
	}
}

// TestStaleEpochCannotWrite: after a takeover (epoch N+1) a write with the old
// fence on STATE, OP, FUNCTION or STEP is rejected, and nothing changes.
func TestStaleEpochCannotWrite(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	old := mustAcquire(t, s, ownerN(t, 1), 12, "op-X")
	ctx := t.Context()
	fnKey := model.Key{PK: testPK, SK: model.FunctionSK("op-X", "api")}
	stepKey := model.Key{PK: testPK, SK: model.StepSK("op-X", 1)}
	stepRow := testStep("op-X", 1, model.StepIntent)
	stepRow.LeaseEpoch = old.Epoch
	// The old owner, still holding the lease, writes everything fenced.
	if err := old.Transact(ctx,
		Create(testOp("op-X", 1, model.OpRunning)),
		Create(model.FunctionRow{Key: fnKey, Classification: model.ClassCodeOnly}),
		Create(stepRow),
	); err != nil {
		t.Fatalf("fenced writes by the holder: %v", err)
	}

	next := expireAndTakeOver(t, s, clock, ownerN(t, 2))
	if next.Epoch != old.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", next.Epoch, old.Epoch+1)
	}
	type snap struct {
		st   model.State
		op   model.Op
		fn   model.FunctionRow
		step model.Step
	}
	take := func() snap {
		st := mustGetState(t, s)
		op := mustGetOp(t, s, "op-X")
		fn, err := s.GetFunction(ctx, testPK, "op-X", "api")
		if err != nil {
			t.Fatal(err)
		}
		step, err := s.GetStep(ctx, testPK, "op-X", 1)
		if err != nil {
			t.Fatal(err)
		}
		return snap{st, op, fn, step}
	}
	before := take()

	// Bypass the local Guard (the stale process's clock may be wrong or frozen):
	// DynamoDB itself must refuse. Fenced puts the epoch in the condition.
	stale := map[string][]Write{
		"STATE": {UpdateState(testPK, old.Fence(), []Change{Set("availability", model.AvailabilityBlocked)})},
		"OP": old.Fenced(
			UpdateRow(model.Key{PK: testPK, SK: model.OpSK("op-X")}, 1, []Change{Set("status", model.OpBlocked)})),
		"FUNCTION": old.Fenced(
			UpdateRow(fnKey, 0, []Change{Set("classification", model.ClassConfigOnly)})),
		"STEP update": old.Fenced(
			UpdateRow(stepKey, 0, []Change{Set("status", model.StepConfirmed)})),
		"STEP create": old.Fenced(
			Create(model.Step{Key: model.Key{PK: testPK, SK: model.StepSK("op-X", 2)}, Kind: model.StepUpdateAlias, Status: model.StepIntent, LeaseEpoch: old.Epoch})),
	}
	for name, ws := range stale {
		err := s.Transact(ctx, ws...)
		if name == "STATE" {
			err = s.Do(ctx, ws[0])
			if !errors.Is(err, ErrConditionFailed) {
				t.Errorf("%s: err = %v, want ErrConditionFailed", name, err)
			}
			continue
		}
		if !errors.Is(err, ErrTransactionCanceled) {
			t.Errorf("%s: err = %v, want ErrTransactionCanceled", name, err)
		}
	}
	if after := take(); after != before {
		t.Fatalf("a stale write changed a row:\nbefore %+v\nafter  %+v", before, after)
	}
	if _, err := s.GetStep(ctx, testPK, "op-X", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a stale Create made a step: %v", err)
	}

	// Through the Lease the stale process is also stopped, and learns why.
	err := old.Transact(ctx, UpdateRow(stepKey, 0, []Change{Set("status", model.StepConfirmed)}))
	if err == nil {
		t.Fatal("stale lease wrote")
	}
	// The new owner can write the same rows with its own fence.
	if err := next.Transact(ctx, UpdateRow(stepKey, 0, []Change{Set("status", model.StepConfirmed)})); err != nil {
		t.Fatalf("new owner: %v", err)
	}
}

// TestStaleLeaseTransactMarksLost: when the clock still says the lease is valid
// but DynamoDB says the epoch moved, Lease.Transact reports ErrLeaseLost.
func TestStaleLeaseTransactMarksLost(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	old := mustAcquire(t, s, ownerN(t, 1), 12, "op-X")
	mustDo(t, s, Create(testOp("op-X", 1, model.OpRunning)))
	// A takeover that the old process's clock knows nothing about.
	clock.Advance(LeaseDuration + time.Second)
	if _, err := s.TakeOver(t.Context(), testPK, ownerN(t, 2)); err != nil {
		t.Fatal(err)
	}
	clock.Advance(-(LeaseDuration + time.Second)) // the frozen process's stale view
	err := old.Transact(t.Context(), UpdateRow(model.Key{PK: testPK, SK: model.OpSK("op-X")}, 1, []Change{Set("status", model.OpBlocked)}))
	if !errors.Is(err, ErrLeaseLost) || !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrLeaseLost and ErrTransactionCanceled", err)
	}
	if err := old.Guard(); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Guard = %v, want ErrLeaseLost", err)
	}
}

// recordDB records the transactions it receives.
type recordDB struct {
	awsapi.DynamoDB
	mu   sync.Mutex
	txns []*dynamodb.TransactWriteItemsInput
}

func (r *recordDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	r.mu.Lock()
	r.txns = append(r.txns, in)
	r.mu.Unlock()
	return r.DynamoDB.TransactWriteItems(ctx, in, o...)
}

// TestFencedWritesCarryTheEpochInTheCondition shows, on the wire, that a fenced
// write to OP/FUNCTION/STEP carries a ConditionCheck on STATE with leaseOwner
// and leaseEpoch (the value is the lease's epoch).
func TestFencedWritesCarryTheEpochInTheCondition(t *testing.T) {
	t.Parallel()
	clock := &leaseClock{t: testNow}
	rec := &recordDB{DynamoDB: &guardDB{t: t, inner: fakeddb.NewDynamoDB(testTable)}}
	s, err := New(rec, testTable, WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-X")
	if err := l.Transact(t.Context(), Create(testOp("op-X", 1, model.OpRunning))); err != nil {
		t.Fatal(err)
	}
	if len(rec.txns) != 1 {
		t.Fatalf("transactions = %d, want 1", len(rec.txns))
	}
	items := rec.txns[0].TransactItems
	if len(items) != 2 || items[0].ConditionCheck == nil {
		t.Fatalf("items = %+v, want a ConditionCheck first, then the write", items)
	}
	cc := items[0].ConditionCheck
	if sk, ok := cc.Key["SK"].(*types.AttributeValueMemberS); !ok || sk.Value != model.SKState {
		t.Fatalf("the check is on %v, want STATE", cc.Key)
	}
	cond := *cc.ConditionExpression
	names := map[string]bool{}
	for _, n := range cc.ExpressionAttributeNames {
		names[n] = true
	}
	if !names["leaseEpoch"] || !names["leaseOwner"] {
		t.Fatalf("condition %q names %v: must include leaseOwner and leaseEpoch", cond, cc.ExpressionAttributeNames)
	}
	var epochs []string
	for _, v := range cc.ExpressionAttributeValues {
		if n, ok := v.(*types.AttributeValueMemberN); ok {
			epochs = append(epochs, n.Value)
		}
	}
	if len(epochs) != 1 || epochs[0] != "4" {
		t.Fatalf("numeric values in the condition = %v, want only the lease epoch 4", epochs)
	}
}

// TestReleaseAndReacquireRaisesEpoch: release keeps the epoch and frees the
// service; the next acquire is a new turn.
func TestReleaseAndReacquireRaisesEpoch(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	a := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	if err := a.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}
	st := mustGetState(t, s)
	want := model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 12, LeaseEpoch: 4}
	if st != want {
		t.Fatalf("after release = %+v, want %+v (epoch kept, owner/expiry/run/op gone)", st, want)
	}
	if err := a.Guard(); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("Guard after Release = %v, want ErrLeaseExpired", err)
	}
	b := mustAcquire(t, s, ownerN(t, 2), 12, "op-B")
	if b.Epoch != 5 {
		t.Fatalf("epoch after re-acquire = %d, want 5", b.Epoch)
	}
	// The old holder cannot release or renew what is no longer its own.
	if err := s.Do(t.Context(), a.ReleaseWrite()); !errors.Is(err, ErrConditionFailed) {
		t.Fatalf("stale release = %v, want ErrConditionFailed", err)
	}
	if st := mustGetState(t, s); st.LeaseOwner != b.Owner || st.Availability != model.AvailabilityBusy {
		t.Fatalf("stale release changed the row: %+v", st)
	}
}

// TestReleaseWriteCombinesWithAnotherRow: S5's close is one transaction (rule 2),
// with extra changes (generation = base+1, Set with the computed value).
func TestReleaseWriteCombinesWithAnotherRow(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	mustDo(t, s, Create(testOp("op-A", 1, model.OpRunning)))
	err := s.Transact(t.Context(),
		l.ReleaseWrite(Set("generation", int64(13))),
		UpdateRow(opKey("op-A"), 1, []Change{Set("status", model.OpSucceeded), Set("closedGeneration", int64(13))}),
	)
	if err != nil {
		t.Fatal(err)
	}
	st := mustGetState(t, s)
	if st.Generation != 13 || st.Availability != model.AvailabilityAvailable || st.LeaseOwner != "" || st.LeaseEpoch != 4 {
		t.Fatalf("state = %+v", st)
	}
	if op := mustGetOp(t, s, "op-A"); op.Status != model.OpSucceeded {
		t.Fatalf("op = %+v", op)
	}
}

// TestAcquireAfterLostResponse (CH-04.7): the acquire was applied but the answer
// was lost.
func TestAcquireAfterLostResponse(t *testing.T) {
	t.Parallel()
	for _, sdkRetry := range []bool{true, false} {
		name := "caller retries"
		if sdkRetry {
			name = "SDK retries the same request"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, lost := newLostStore(t, sdkRetry)
			seedAvailable(t, s, 12, 3)
			o := ownerN(t, 1)
			lost.arm()
			l, err := s.Acquire(t.Context(), testPK, o, 12, "op-A")
			if !sdkRetry {
				if err == nil || errors.Is(err, ErrConditionFailed) {
					t.Fatalf("first call = %v, want a transient error", err)
				}
				// Same owner (unique per process): the row already says it is ours.
				l, err = s.Acquire(t.Context(), testPK, o, 12, "op-A")
			}
			if err != nil {
				t.Fatalf("Acquire = %v, want success (own write)", err)
			}
			if st := mustGetState(t, s); st.LeaseEpoch != 4 || st.LeaseOwner != o.Name || l.Epoch != 4 {
				t.Fatalf("state %+v lease epoch %d: the epoch must go up once", st, l.Epoch)
			}
			if err := l.Guard(); err != nil {
				t.Fatalf("Guard: %v", err)
			}
		})
	}
	t.Run("another owner is not mistaken for ours", func(t *testing.T) {
		t.Parallel()
		s, _ := newLeaseStore(t)
		seedAvailable(t, s, 12, 3)
		mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
		if _, err := s.Acquire(t.Context(), testPK, ownerN(t, 2), 12, "op-A"); !errors.Is(err, ErrConditionFailed) {
			t.Fatalf("err = %v, want ErrConditionFailed", err)
		}
	})
}

func TestRenewAfterLostResponse(t *testing.T) {
	t.Parallel()
	for _, sdkRetry := range []bool{true, false} {
		t.Run(map[bool]string{true: "SDK retries", false: "caller retries"}[sdkRetry], func(t *testing.T) {
			t.Parallel()
			s, lost := newLostStore(t, sdkRetry)
			seedAvailable(t, s, 12, 3)
			l := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
			lost.arm()
			err := l.Renew(t.Context())
			if !sdkRetry {
				if err == nil || errors.Is(err, ErrConditionFailed) || errors.Is(err, ErrLeaseLost) {
					t.Fatalf("first renewal = %v, want a transient error that does NOT mark the lease lost", err)
				}
				err = l.Renew(t.Context())
			}
			if err != nil {
				t.Fatalf("Renew = %v", err)
			}
			if st := mustGetState(t, s); st.LeaseEpoch != 4 || st.LeaseOwner != l.Owner {
				t.Fatalf("state = %+v, want the same identity", st)
			}
			if err := l.Guard(); err != nil {
				t.Fatalf("Guard: %v", err)
			}
		})
	}
}

func TestTakeoverAfterLostResponse(t *testing.T) {
	t.Parallel()
	s, lost := newLostStore(t, false)
	seedAvailable(t, s, 12, 3)
	// Acquire at the fixed test time, then take over after expiry: the store of
	// newLostStore has a fixed clock, so seed an already expired lease directly.
	mustDo(t, s, UpdateState(testPK, Fence{Epoch: 3}, []Change{
		Set("leaseOwner", "old"), Set("leaseEpoch", int64(4)), Set("availability", model.AvailabilityBusy),
		Set("leaseExpiresAt", testNow.Add(-time.Minute).UnixMilli()), Set("leaseRunId", "1/1"),
	}))
	o := ownerN(t, 2)
	lost.arm()
	if _, err := s.TakeOver(t.Context(), testPK, o); err == nil || errors.Is(err, ErrConditionFailed) {
		t.Fatalf("first call = %v, want a transient error", err)
	}
	l, err := s.TakeOver(t.Context(), testPK, o)
	if err != nil {
		t.Fatalf("second call = %v, want the lease it already holds", err)
	}
	if l.Epoch != 5 || mustGetState(t, s).LeaseEpoch != 5 {
		t.Fatalf("epoch = %d, want 5 (once)", l.Epoch)
	}
}

func TestOwnerIsUnique(t *testing.T) {
	t.Parallel()
	a, err := NewOwner(4821, 1, "exec-1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewOwner(4821, 1, "exec-2")
	c, _ := NewOwner(4821, 2, "exec-1")
	if a.RunID != "4821/1" || c.RunID != "4821/2" {
		t.Fatalf("RunID = %q, %q; want <runID>/<attempt>", a.RunID, c.RunID)
	}
	if a.Name == b.Name || a.Name == c.Name || b.Name == c.Name {
		t.Fatalf("two processes of the same job (or attempt) share a leaseOwner: %q %q %q", a.Name, b.Name, c.Name)
	}
	if again, _ := NewOwner(4821, 1, "exec-1"); again != a {
		t.Fatal("NewOwner must be deterministic for the same inputs")
	}
	for _, bad := range []struct {
		run     int64
		attempt int
		exec    string
	}{{0, 1, "x"}, {1, 0, "x"}, {-1, 1, "x"}, {1, 1, ""}, {1, 1, "  "}} {
		if _, err := NewOwner(bad.run, bad.attempt, bad.exec); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("NewOwner(%+v) = %v, want ErrInvalidInput", bad, err)
		}
	}
	seen := map[string]bool{}
	for range 50 {
		id := NewExecID()
		if len(id) < 32 || seen[id] {
			t.Fatalf("NewExecID = %q (duplicate or short)", id)
		}
		seen[id] = true
	}
}

func TestCurrentStateFromErrors(t *testing.T) {
	t.Parallel()
	if _, ok := CurrentState(nil); ok {
		t.Error("nil error")
	}
	if _, ok := CurrentState(errors.New("x")); ok {
		t.Error("untyped error")
	}
}

// TestDynamoWritesIgnoreThe30sMargin (item: guard split): with 10 s left Guard
// (for AWS) refuses, but annotating in DynamoDB is allowed; a lost or released
// lease is refused by both.
func TestDynamoWritesIgnoreThe30sMargin(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-X")
	mustDo(t, s, Create(testOp("op-X", 1, model.OpRunning)))
	clock.Advance(LeaseDuration - 10*time.Second)
	if err := l.Guard(); !errors.Is(err, ErrLeaseTooShort) {
		t.Fatalf("Guard = %v, want ErrLeaseTooShort", err)
	}
	if err := l.GuardWrite(); err != nil {
		t.Fatalf("GuardWrite = %v, want nil", err)
	}
	if err := l.Transact(t.Context(), UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpBlocked)})); err != nil {
		t.Fatalf("annotation with 10 s left: %v", err)
	}
	if err := l.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := l.GuardWrite(); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("GuardWrite after Release = %v", err)
	}
	if err := l.Transact(t.Context(), Create(testOp("op-Y", 1, model.OpPending))); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("Transact after Release = %v", err)
	}
	// Renew after Release: ErrLeaseLost although nothing was stolen (documented).
	if err := l.Renew(t.Context()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew after Release = %v, want ErrLeaseLost", err)
	}
}

// TestTransactStateBlocksOpAndState: OP=BLOCKED and STATE=BLOCKED in one
// transaction through the Lease, fenced.
func TestTransactStateBlocksOpAndState(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-X")
	mustDo(t, s, Create(testOp("op-X", 1, model.OpRunning)))
	clock.Advance(LeaseDuration - 5*time.Second) // short: still allowed (annotation)
	err := l.TransactState(t.Context(),
		[]Change{Set("availability", model.AvailabilityBlocked)}, nil,
		UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpBlocked)}))
	if err != nil {
		t.Fatal(err)
	}
	if st := mustGetState(t, s); st.Availability != model.AvailabilityBlocked || st.LeaseOwner != l.Owner || st.LeaseEpoch != 4 {
		t.Fatalf("state = %+v", st)
	}
	if op := mustGetOp(t, s, "op-X"); op.Status != model.OpBlocked {
		t.Fatalf("op = %+v", op)
	}

	t.Run("a failed extra condition does not mark the lease lost", func(t *testing.T) {
		// The OP revision is right (read from the row); only the extra
		// condition on STATE fails (availability is BLOCKED, not AVAILABLE).
		rev := mustGetOp(t, s, "op-X").Revision
		err := l.TransactState(t.Context(),
			[]Change{Set("availability", model.AvailabilityBusy)},
			[]Cond{Eq("availability", model.AvailabilityAvailable)},
			UpdateRow(opKey("op-X"), rev, []Change{Set("status", model.OpRunning)}))
		var tce *TransactionCanceledError
		if !errors.As(err, &tce) || errors.Is(err, ErrLeaseLost) {
			t.Fatalf("err = %v, want plain ErrTransactionCanceled", err)
		}
		if !tce.Reasons[0].ConditionFailed() || tce.Reasons[1].ConditionFailed() {
			t.Fatalf("reasons = %+v: only the STATE condition may fail", tce.Reasons)
		}
		if err := l.GuardWrite(); err != nil {
			t.Fatalf("lease wrongly marked lost: %v", err)
		}
		if st := mustGetState(t, s); st.Availability != model.AvailabilityBlocked {
			t.Fatalf("state changed: %+v", st)
		}
		if op := mustGetOp(t, s, "op-X"); op.Status != model.OpBlocked || op.Revision != rev {
			t.Fatalf("op changed in a canceled transaction: %+v", op)
		}
	})
}

// TestTransactStateAfterTakeoverFails: the old owner cannot block after a takeover
// and learns it lost the lease; nothing changes.
func TestTransactStateAfterTakeoverFails(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	old := mustAcquire(t, s, ownerN(t, 1), 12, "op-X")
	mustDo(t, s, Create(testOp("op-X", 1, model.OpRunning)))
	expireAndTakeOver(t, s, clock, ownerN(t, 2))
	before := mustGetState(t, s)
	err := old.TransactState(t.Context(),
		[]Change{Set("availability", model.AvailabilityBlocked)}, nil,
		UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpBlocked)}))
	if !errors.Is(err, ErrLeaseLost) || !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrLeaseLost and ErrTransactionCanceled", err)
	}
	if mustGetState(t, s) != before || mustGetOp(t, s, "op-X").Status != model.OpRunning {
		t.Fatal("a stale TransactState changed rows")
	}
	if err := old.GuardWrite(); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("GuardWrite = %v", err)
	}
}

// interleaveDB runs hook once, just before the first UpdateItem reaches the
// table: another deploy acquires and releases between our read and our write.
type interleaveDB struct {
	awsapi.DynamoDB
	once sync.Once
	hook func()
}

func (d *interleaveDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	d.once.Do(d.hook)
	return d.DynamoDB.UpdateItem(ctx, in, o...)
}

// TestAcquireRetriesAfterQuickAcquireRelease: between GetState and the write,
// another deploy acquired and released (same generation, epoch moved). The fence
// fails, the row is AVAILABLE again, and Acquire re-reads and wins at epoch+2.
func TestAcquireRetriesAfterQuickAcquireRelease(t *testing.T) {
	t.Parallel()
	fake := fakeddb.NewDynamoDB(testTable)
	clock := &leaseClock{t: testNow}
	other, err := New(&guardDB{t: t, inner: fake}, testTable, WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	seedAvailable(t, other, 12, 3)
	idb := &interleaveDB{DynamoDB: &guardDB{t: t, inner: fake}}
	idb.hook = func() {
		l, err := other.Acquire(t.Context(), testPK, ownerN(t, 9), 12, "op-other")
		if err != nil {
			t.Errorf("interleaved acquire: %v", err)
			return
		}
		if err := l.Release(t.Context()); err != nil {
			t.Errorf("interleaved release: %v", err)
		}
	}
	s, err := New(idb, testTable, WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.Acquire(t.Context(), testPK, ownerN(t, 1), 12, "op-A")
	if err != nil {
		t.Fatalf("Acquire = %v, want success on the second read", err)
	}
	if l.Epoch != 5 {
		t.Fatalf("epoch = %d, want 5 (3, +1 other acquire, +1 ours)", l.Epoch)
	}
	if st := mustGetState(t, s); st.LeaseOwner != l.Owner || st.LeaseEpoch != 5 {
		t.Fatalf("state = %+v", st)
	}
}

// countDB counts the transactions that reach DynamoDB and can fail UpdateItem
// with a transient error that is NOT applied.
type countDB struct {
	awsapi.DynamoDB
	mu      sync.Mutex
	txns    int
	failUpd bool
}

func (c *countDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	c.mu.Lock()
	c.txns++
	c.mu.Unlock()
	return c.DynamoDB.TransactWriteItems(ctx, in, o...)
}

func (c *countDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	c.mu.Lock()
	fail := c.failUpd
	c.mu.Unlock()
	if fail {
		return nil, timeoutErr{}
	}
	return c.DynamoDB.UpdateItem(ctx, in, o...)
}

// GetItem honours a canceled context, as the real client does.
func (c *countDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.DynamoDB.GetItem(ctx, in, o...)
}

func (c *countDB) set(fail bool) {
	c.mu.Lock()
	c.failUpd = fail
	c.mu.Unlock()
}

func (c *countDB) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.txns
}

func newCountStore(t *testing.T) (*Store, *leaseClock, *countDB) {
	t.Helper()
	clock := &leaseClock{t: testNow}
	db := &countDB{DynamoDB: &guardDB{t: t, inner: fakeddb.NewDynamoDB(testTable)}}
	s, err := New(db, testTable, WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	return s, clock, db
}

// TestTransactStateRefusedByGuardWrite: a released or lost lease never reaches
// DynamoDB (no transaction is sent), and the error says which.
func TestTransactStateRefusedByGuardWrite(t *testing.T) {
	t.Parallel()
	blocked := []Change{Set("availability", model.AvailabilityBlocked)}
	t.Run("released", func(t *testing.T) {
		t.Parallel()
		s, _, db := newCountStore(t)
		seedAvailable(t, s, 12, 3)
		l := mustAcquire(t, s, ownerN(t, 1), 12, "op-X")
		if err := l.Release(t.Context()); err != nil {
			t.Fatal(err)
		}
		before := db.count()
		if err := l.TransactState(t.Context(), blocked, nil); !errors.Is(err, ErrLeaseExpired) {
			t.Fatalf("err = %v, want ErrLeaseExpired", err)
		}
		if db.count() != before {
			t.Fatal("a released lease sent a transaction to DynamoDB")
		}
	})
	t.Run("lost", func(t *testing.T) {
		t.Parallel()
		s, clock, db := newCountStore(t)
		seedAvailable(t, s, 12, 3)
		old := mustAcquire(t, s, ownerN(t, 1), 12, "op-X")
		expireAndTakeOver(t, s, clock, ownerN(t, 2))
		if err := old.Renew(t.Context()); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("Renew = %v", err)
		}
		before := db.count()
		if err := old.TransactState(t.Context(), blocked, nil); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("err = %v, want ErrLeaseLost", err)
		}
		if err := old.Transact(t.Context(), Create(testOp("op-Z", 1, model.OpPending))); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("Transact err = %v, want ErrLeaseLost", err)
		}
		if db.count() != before {
			t.Fatal("a lost lease sent a transaction to DynamoDB")
		}
	})
}

// TestTransactStateNoRowIsNotLost (H1): when the canceled STATE row does not
// exist (nothing to compare), the error is returned and the lease is not marked lost.
func TestTransactStateNoRowIsNotLost(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	l := newLease(s, testPK, ownerN(t, 1), 4, testNow.Add(LeaseDuration).UnixMilli()) // no STATE in the table
	err := l.TransactState(t.Context(), []Change{Set("availability", model.AvailabilityBlocked)}, nil)
	if !errors.Is(err, ErrTransactionCanceled) || errors.Is(err, ErrLeaseLost) {
		t.Fatalf("err = %v, want plain ErrTransactionCanceled", err)
	}
	if err := l.GuardWrite(); err != nil {
		t.Fatalf("lease marked lost for a missing row: %v", err)
	}
}

// TestRenewTransientErrorKeepsLocalExpiry: a failed renewal must not move the
// expiry this process believes in.
func TestRenewTransientErrorKeepsLocalExpiry(t *testing.T) {
	t.Parallel()
	s, clock, db := newCountStore(t)
	seedAvailable(t, s, 12, 3)
	l := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	before := l.ExpiresAt()
	clock.Advance(RenewEvery)
	db.set(true)
	err := l.Renew(t.Context())
	if err == nil || errors.Is(err, ErrConditionFailed) || errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Renew = %v, want a transient error", err)
	}
	if got := l.ExpiresAt(); got != before {
		t.Fatalf("local expiry moved to %d after a failed renewal (was %d)", got, before)
	}
	if st := mustGetState(t, s); st.LeaseExpiresAt != before {
		t.Fatalf("row expiry = %d, want %d", st.LeaseExpiresAt, before)
	}
	db.set(false)
	if err := l.Renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	if l.ExpiresAt() <= before {
		t.Fatal("successful renewal did not extend")
	}
}

// TestSetExpiryNeverShrinks: renewals confirmed out of order cannot shorten the
// expiry; only Release resets it to zero.
func TestSetExpiryNeverShrinks(t *testing.T) {
	t.Parallel()
	s, _ := newLeaseStore(t)
	l := newLease(s, testPK, ownerN(t, 1), 4, 1000)
	l.setExpiry(2000)
	l.setExpiry(1500)
	if got := l.ExpiresAt(); got != 2000 {
		t.Fatalf("expiry = %d, want 2000", got)
	}
	l.setExpiry(0)
	if got := l.ExpiresAt(); got != 0 {
		t.Fatalf("expiry after release = %d, want 0", got)
	}
}

// DEV-898: Guard never calls DynamoDB, so a process that froze and woke up after a takeover still passes it.
// GuardStrong reads STATE and refuses it.
func TestGuardStrongRefusesAProcessThatWokeUpAfterATakeover(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	seedAvailable(t, s, 12, 3)
	zombie := mustAcquire(t, s, ownerN(t, 1), 12, "op-A")
	if err := zombie.GuardStrong(t.Context()); err != nil {
		t.Fatalf("the owner passes: %v", err)
	}

	// The process freezes; its lease expires and another one takes over. The zombie has not heard of it.
	next := expireAndTakeOver(t, s, clock, ownerN(t, 2))
	clock.Advance(-LeaseDuration) // its own clock still says the lease is fine
	if err := zombie.Guard(); err != nil {
		t.Fatalf("Guard alone cannot see the takeover, got %v", err)
	}

	err := zombie.GuardStrong(t.Context())
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("GuardStrong after a takeover = %v, want ErrLeaseLost", err)
	}
	if err := zombie.Guard(); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("the refusal marks the lease lost, Guard = %v", err)
	}
	if err := next.GuardStrong(t.Context()); err != nil {
		t.Fatalf("the new owner passes: %v", err)
	}
}

// A STATE that cannot be read refuses the call (fail closed) and does not mark the lease lost.
func TestGuardStrongFailsClosedWhenStateCannotBeRead(t *testing.T) {
	t.Parallel()
	s, clock := newLeaseStore(t)
	l := newLease(s, "SERVICE#missing", ownerN(t, 1), 3, clock.Now().Add(LeaseDuration).UnixMilli())

	err := l.GuardStrong(t.Context())
	if err == nil || errors.Is(err, ErrLeaseLost) {
		t.Fatalf("err = %v, want a refusal that is not ErrLeaseLost", err)
	}
	if gerr := l.Guard(); gerr != nil {
		t.Fatalf("an unreadable row does not prove the lease lost: %v", gerr)
	}
}
