package recover

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// flakyUpdates fails every UpdateItem (the renewal) once armed.
type flakyUpdates struct {
	awsapi.DynamoDB
	fail  atomic.Bool
	calls atomic.Int64
}

func (d *flakyUpdates) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	d.calls.Add(1)
	if d.fail.Load() {
		return nil, errors.New("dynamodb unreachable")
	}
	return d.DynamoDB.UpdateItem(ctx, in, o...)
}

func renewFixture(t *testing.T) (*store.Lease, *flakyUpdates, *rbClock, *store.Store) {
	t.Helper()
	clk := &rbClock{t: time.UnixMilli(1_700_000_000_000)}
	db := &flakyUpdates{DynamoDB: fault.NewDynamoDB(testTable)}
	st, err := store.New(db, testTable, store.WithClock(clk.Now))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Do(t.Context(), store.Create(model.State{Key: model.Key{PK: rbPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 1})); err != nil {
		t.Fatal(err)
	}
	o, err := store.NewOwner(4900, 1, "exec-r")
	if err != nil {
		t.Fatal(err)
	}
	l, err := st.Acquire(t.Context(), rbPK, o, 1, rbOp)
	if err != nil {
		t.Fatal(err)
	}
	return l, db, clk, st
}

func TestRollbackRenewalKeepsTheLeaseAlive(t *testing.T) {
	l, _, clk, st := renewFixture(t)
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	r := startRenewal(work, l, func(ctx context.Context, d time.Duration) error { return clk.Sleep(ctx, d) }, st.NowMillis, cancel, time.Minute, time.Second)
	for range 200 { // the virtual clock runs 3 minutes ahead of the original expiry
		time.Sleep(time.Millisecond)
		if clk.Now().Sub(time.UnixMilli(1_700_000_000_000)) > 7*time.Minute {
			break
		}
	}
	r.Stop()
	if work.Err() != nil {
		t.Fatalf("the work was cancelled while renewals succeed: %v", context.Cause(work))
	}
	if err := l.Guard(); err != nil && !errors.Is(err, store.ErrLeaseTooShort) && !errors.Is(err, store.ErrLeaseExpired) {
		t.Fatalf("guard: %v", err)
	}
	r.Stop() // idempotent
}

// When the lease cannot be renewed the work is cancelled BEFORE it expires, with a cause the block maps to
// LEASE_LOST: some reads carry no Guard, so only the cancellation protects them.
func TestRollbackRenewalCancelsTheWorkBeforeTheLeaseExpires(t *testing.T) {
	l, db, clk, st := renewFixture(t)
	db.fail.Store(true)
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var cancelledLeft atomic.Int64
	cancelledLeft.Store(-1)
	r := startRenewal(work, l, func(ctx context.Context, d time.Duration) error { return clk.Sleep(ctx, d) }, st.NowMillis, func(cause error) {
		cancelledLeft.Store(l.ExpiresAt() - st.NowMillis())
		cancel(cause)
	}, time.Minute, time.Second)
	defer r.Stop()
	<-work.Done()
	if cause := context.Cause(work); !errors.Is(cause, ErrRollbackLease) {
		t.Fatalf("cause = %v, want ErrRollbackLease", cause)
	}
	if left := cancelledLeft.Load(); left <= 0 {
		t.Fatalf("the work was cancelled with %d ms left: it must stop BEFORE the lease expires", left)
	}
	if rollbackBlockReason(context.Cause(work)) != model.BlockLeaseLost {
		t.Fatal("a lease that could not be renewed must block LEASE_LOST")
	}
	if db.calls.Load() == 0 {
		t.Fatal("it never tried to renew")
	}
}

func TestRollbackRenewalStopsWhenTheLeaseIsLost(t *testing.T) {
	l, _, clk, st := renewFixture(t)
	clk.Advance(store.LeaseDuration + time.Second)
	rival, err := store.NewOwner(4901, 1, "exec-rival")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TakeOver(t.Context(), rbPK, rival); err != nil {
		t.Fatal(err)
	}
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	// The holder renews with an expiry it still believes in: the fence refuses it.
	r := startRenewal(work, l, func(ctx context.Context, d time.Duration) error { return nil }, func() int64 { return l.ExpiresAt() - int64(time.Hour/time.Millisecond) }, cancel, time.Minute, time.Second)
	defer r.Stop()
	<-work.Done()
	if !errors.Is(context.Cause(work), store.ErrLeaseLost) {
		t.Fatalf("cause = %v, want the lost lease", context.Cause(work))
	}
}
