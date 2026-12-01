package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// overlapDB records how many DynamoDB writes are in flight at once.
type overlapDB struct {
	awsapi.DynamoDB
	inflight, peak atomic.Int32
	hold           chan struct{} // when set, a write blocks here until it is closed
	entered        chan struct{} // signaled when a write is in flight
}

func (d *overlapDB) enter() func() {
	n := d.inflight.Add(1)
	for {
		p := d.peak.Load()
		if n <= p || d.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if d.entered != nil {
		select {
		case d.entered <- struct{}{}:
		default:
		}
	}
	if d.hold != nil {
		<-d.hold
	}
	time.Sleep(time.Millisecond) // widen the window so an unguarded overlap shows up
	return func() { d.inflight.Add(-1) }
}

func (d *overlapDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	defer d.enter()()
	return d.DynamoDB.PutItem(ctx, in, o...)
}

func (d *overlapDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	defer d.enter()()
	return d.DynamoDB.UpdateItem(ctx, in, o...)
}

func (d *overlapDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	defer d.enter()()
	return d.DynamoDB.TransactWriteItems(ctx, in, o...)
}

func newOverlapStore(t *testing.T) (*Store, *overlapDB) {
	t.Helper()
	db := &overlapDB{DynamoDB: fakeddb.NewDynamoDB(testTable)}
	s, err := New(db, testTable)
	if err != nil {
		t.Fatal(err)
	}
	return s, db
}

// The write gate: whatever the kind of write (Create, Update, Transact), the process never
// has two DynamoDB writes in flight.
func TestWriteGateNeverOverlapsWrites(t *testing.T) {
	t.Parallel()
	s, db := newOverlapStore(t)
	mustDo(t, s, Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable}))
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := model.Key{PK: testPK, SK: model.StepSK("op-gate", int64(i+1))}
			switch i % 3 {
			case 0:
				_ = s.Do(t.Context(), Create(model.Step{Key: key, Kind: model.StepPreflight, Status: model.StepIntent}))
			case 1:
				_ = s.Do(t.Context(), UpdateRow(model.Key{PK: testPK, SK: model.SKState}, 0, []Change{Set("availability", model.AvailabilityAvailable)}))
			default:
				_ = s.Transact(t.Context(), Create(model.Step{Key: key, Kind: model.StepPreflight, Status: model.StepIntent}))
			}
		}()
	}
	wg.Wait()
	if got := db.peak.Load(); got != 1 {
		t.Fatalf("peak concurrent DynamoDB writes = %d, want 1", got)
	}
}

// A writer waiting for the gate gives up when its context ends, and its write is never sent.
func TestWriteGateWaitEndsWithTheContext(t *testing.T) {
	t.Parallel()
	s, db := newOverlapStore(t)
	db.hold = make(chan struct{})
	db.entered = make(chan struct{}, 1)
	first := make(chan error, 1)
	go func() {
		first <- s.Do(t.Context(), Create(model.Step{Key: model.Key{PK: testPK, SK: model.StepSK("op-gate", 1)}, Kind: model.StepPreflight, Status: model.StepIntent}))
	}()
	<-db.entered // the first write holds the gate
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := s.Do(ctx, Create(model.Step{Key: model.Key{PK: testPK, SK: model.StepSK("op-gate", 2)}, Kind: model.StepPreflight, Status: model.StepIntent}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("second write = %v, want context.Canceled", err)
	}
	close(db.hold)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetStep(t.Context(), testPK, "op-gate", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the refused write reached DynamoDB: %v", err)
	}
}
