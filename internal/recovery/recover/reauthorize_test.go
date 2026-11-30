package recover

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
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	testTable = "recovery-test"
	testOpID  = "op-X"
)

var testPK = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

// countingDB counts every write that reaches DynamoDB.
type countingDB struct {
	awsapi.DynamoDB
	writes atomic.Int64
	// updates counts the UpdateItem calls: the lease renewals.
	updates atomic.Int64
}

func (c *countingDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	c.writes.Add(1)
	return c.DynamoDB.PutItem(ctx, in, o...)
}

func (c *countingDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	c.writes.Add(1)
	c.updates.Add(1)
	return c.DynamoDB.UpdateItem(ctx, in, o...)
}

func (c *countingDB) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, o ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	c.writes.Add(1)
	return c.DynamoDB.DeleteItem(ctx, in, o...)
}

func (c *countingDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	c.writes.Add(1)
	return c.DynamoDB.TransactWriteItems(ctx, in, o...)
}

// hookStore lets a test change the world right after a read, to simulate a
// race between the read and the write.
type hookStore struct {
	*store.Store
	afterGetState func()
	afterGetOp    func()
}

func (h *hookStore) GetState(ctx context.Context, pk string) (model.State, error) {
	s, err := h.Store.GetState(ctx, pk)
	if err == nil && h.afterGetState != nil {
		h.afterGetState()
	}
	return s, err
}

func (h *hookStore) GetOp(ctx context.Context, pk, id string) (model.Op, error) {
	o, err := h.Store.GetOp(ctx, pk, id)
	if err == nil && h.afterGetOp != nil {
		h.afterGetOp()
	}
	return o, err
}

type fixture struct {
	st *store.Store
	db *countingDB
}

// newFixture seeds STATE (generation, lease) and OP op-X (PENDING, base).
func newFixture(t *testing.T, stateGen, opBase int64) *fixture {
	t.Helper()
	db := &countingDB{DynamoDB: fault.NewDynamoDB(testTable)}
	st, err := store.New(db, testTable, store.WithClock(func() time.Time { return time.UnixMilli(1_700_000_000_000) }))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{st: st, db: db}
	f.do(t, store.Create(model.State{
		Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: stateGen,
	}))
	f.do(t, store.Create(model.Op{
		Key:  model.Key{PK: testPK, SK: model.OpSK(testOpID)},
		Kind: model.OpKindDeploy, Status: model.OpPending, Direction: model.DirectionForward,
		Revision: 1, BaseGeneration: opBase,
	}))
	db.writes.Store(0)
	return f
}

func (f *fixture) do(t *testing.T, w store.Write) {
	t.Helper()
	if err := f.st.Do(t.Context(), w); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func (f *fixture) op(t *testing.T) model.Op {
	t.Helper()
	op, err := f.st.GetOp(t.Context(), testPK, testOpID)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func input() ReauthorizeInput {
	return ReauthorizeInput{PK: testPK, OpID: testOpID, Actor: "nico", Reason: "hotfix approved, other deploy is unrelated"}
}

// TestStalePackageIsRejected: the OP was prepared against generation 12, another
// deploy closed (13): the generation rule rejects it with a typed error and the
// check writes nothing to DynamoDB.
func TestStalePackageIsRejected(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	op := f.op(t)
	state, err := f.st.GetState(t.Context(), testPK)
	if err != nil {
		t.Fatal(err)
	}
	err = planner.CheckOpGeneration(op, state)
	var stale *planner.StalePackageError
	if !errors.Is(err, planner.ErrStalePackage) || !errors.As(err, &stale) || stale.Base != 12 || stale.Current != 13 {
		t.Fatalf("err = %v, want StalePackageError{12, 13}", err)
	}
	if n := f.db.writes.Load(); n != 0 {
		t.Fatalf("%d DynamoDB writes while rejecting, want 0", n)
	}
	if got := f.op(t); got.BaseGeneration != 12 || got.Revision != 1 {
		t.Fatalf("op changed by the rejection: %+v", got)
	}
}

// TestReauthorizePasses: the same stale OP passes the generation rule after
// reauthorize, and the authorization is recorded.
func TestReauthorizePasses(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	res, err := Reauthorize(t.Context(), f.st, input())
	if err != nil {
		t.Fatalf("Reauthorize: %v", err)
	}
	if !res.Changed || res.PreviousBase != 12 || res.NewBase != 13 {
		t.Fatalf("result = %+v", res)
	}
	op := f.op(t)
	state, _ := f.st.GetState(t.Context(), testPK)
	if err := planner.CheckOpGeneration(op, state); err != nil {
		t.Fatalf("after reauthorize the op must pass: %v", err)
	}
	if op.ReauthorizedBy != "nico" || op.ReauthorizeReason != input().Reason || op.ReauthorizedFromGeneration != 12 {
		t.Fatalf("reauthorize record = %q / %q / %d", op.ReauthorizedBy, op.ReauthorizeReason, op.ReauthorizedFromGeneration)
	}
	if op.AdoptActor != "" || op.AdoptReason != "" {
		t.Fatalf("adopt fields touched: %+v", op)
	}
	if op.Revision != 2 || op.Status != model.OpPending {
		t.Fatalf("op = %+v", op)
	}
}

func TestReauthorizeRequiresReasonAndActor(t *testing.T) {
	t.Parallel()
	for name, mod := range map[string]func(*ReauthorizeInput){
		"empty reason":    func(i *ReauthorizeInput) { i.Reason = "" },
		"blank reason":    func(i *ReauthorizeInput) { i.Reason = " \t\n" },
		"empty actor":     func(i *ReauthorizeInput) { i.Actor = "" },
		"blank actor":     func(i *ReauthorizeInput) { i.Actor = "  " },
		"empty op":        func(i *ReauthorizeInput) { i.OpID = "" },
		"empty partition": func(i *ReauthorizeInput) { i.PK = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 13, 12)
			in := input()
			mod(&in)
			_, err := Reauthorize(t.Context(), f.st, in)
			if !errors.Is(err, store.ErrInvalidInput) {
				t.Fatalf("err = %v, want store.ErrInvalidInput", err)
			}
			if n := f.db.writes.Load(); n != 0 {
				t.Fatalf("%d writes", n)
			}
			if f.op(t).BaseGeneration != 12 {
				t.Fatal("op was rebased without a reason")
			}
		})
	}
}

// TestReauthorizeIsIdempotent: an OP already at the current generation is left
// alone (no write), and repeating a successful reauthorize writes nothing.
func TestReauthorizeIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 13)
	res, err := Reauthorize(t.Context(), f.st, input())
	if err != nil || res.Changed {
		t.Fatalf("current op: res=%+v err=%v", res, err)
	}
	if n := f.db.writes.Load(); n != 0 {
		t.Fatalf("%d writes on a current op, want 0", n)
	}

	g := newFixture(t, 13, 12)
	if _, err := Reauthorize(t.Context(), g.st, input()); err != nil {
		t.Fatal(err)
	}
	before := g.db.writes.Load()
	res, err = Reauthorize(t.Context(), g.st, input())
	if err != nil || res.Changed {
		t.Fatalf("second call: res=%+v err=%v", res, err)
	}
	if g.db.writes.Load() != before || g.op(t).Revision != 2 {
		t.Fatal("second reauthorize wrote")
	}
}

// TestReauthorizeRace: two reauthorize on the same OP at once; exactly one wins
// and the other sees the new revision (conflict), never two applied.
func TestReauthorizeRace(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 2)
	results := make([]ReauthorizeResult, 2)
	for i, actor := range []string{"ana", "beto"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in := input()
			in.Actor = actor
			<-start
			results[i], errs[i] = Reauthorize(t.Context(), f.st, in)
		}()
	}
	close(start)
	wg.Wait()

	ok := 0
	for i, err := range errs {
		switch {
		case err == nil:
			// A loser that read after the winner sees a current op: a no-op.
			if results[i].Changed {
				ok++
			}
		case errors.Is(err, ErrReauthorizeConflict), errors.Is(err, ErrAuthorizationRecorded):
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d reauthorize succeeded (%v), want exactly 1 applied", ok, errs)
	}
	if got := f.op(t); got.Revision != 2 || got.BaseGeneration != 13 {
		t.Fatalf("op = %+v", got)
	}
}

// TestReauthorizeOpChangedAfterRead: the OP moves between the read and the write
// (revision condition of UpdateRow): the write fails and nothing is overwritten.
func TestReauthorizeOpChangedAfterRead(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	h := &hookStore{Store: f.st}
	h.afterGetOp = func() {
		f.do(t, store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, 1,
			[]store.Change{store.Set("phase", model.PhaseObserving)}))
	}
	_, err := Reauthorize(t.Context(), h, input())
	if !errors.Is(err, ErrReauthorizeConflict) {
		t.Fatalf("err = %v, want ErrReauthorizeConflict", err)
	}
	if got := f.op(t); got.BaseGeneration != 12 || got.Revision != 2 {
		t.Fatalf("op = %+v", got)
	}
}

// TestReauthorizeRunningOpIsRefused: an OP that already started is not rebased.
// (A change between the read and the write is covered by the revision condition,
// see TestReauthorizeOpChangedAfterRead.)
func TestReauthorizeRunningOpIsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	f.do(t, store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, 1, []store.Change{store.Set("status", model.OpRunning)}))
	f.db.writes.Store(0)
	_, err := Reauthorize(t.Context(), f.st, input())
	if !errors.Is(err, ErrNotReauthorizable) {
		t.Fatalf("err = %v, want ErrNotReauthorizable", err)
	}
	if f.op(t).BaseGeneration != 12 || f.db.writes.Load() != 0 {
		t.Fatal("running op was rebased")
	}
}

// TestReauthorizeGenerationMovedAfterRead: another deploy closes between the
// read and the write; the generation condition on STATE rejects the write.
func TestReauthorizeGenerationMovedAfterRead(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	h := &hookStore{Store: f.st}
	h.afterGetState = func() {
		f.do(t, store.UpdateState(testPK, store.Fence{}, []store.Change{store.Set("generation", int64(14))}))
	}
	_, err := Reauthorize(t.Context(), h, input())
	if !errors.Is(err, ErrReauthorizeConflict) {
		t.Fatalf("err = %v, want ErrReauthorizeConflict", err)
	}
	if got := f.op(t); got.BaseGeneration != 12 || got.Revision != 1 {
		t.Fatalf("op = %+v", got)
	}
}

// TestReauthorizeWithOthersLease: the caller's fence does not match the lease in
// STATE (someone else holds it, or the epoch is old): rejected, nothing written.
func TestReauthorizeWithOthersLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	f.do(t, store.UpdateState(testPK, store.Fence{}, []store.Change{
		store.Set("leaseOwner", "run-9/1"), store.Set("leaseEpoch", int64(5)),
	}))
	f.db.writes.Store(0)

	for name, fence := range map[string]store.Fence{
		"no lease claimed": {},
		"old epoch":        {Owner: "run-9/1", Epoch: 4},
		"other owner":      {Owner: "run-1/1", Epoch: 5},
	} {
		in := input()
		in.Fence = fence
		_, err := Reauthorize(t.Context(), f.st, in)
		if !errors.Is(err, ErrLeaseMismatch) {
			t.Fatalf("%s: err = %v, want ErrLeaseMismatch", name, err)
		}
		if f.db.writes.Load() != 0 || f.op(t).BaseGeneration != 12 {
			t.Fatalf("%s: wrote with a bad fence", name)
		}
	}

	// Control: the holder's own fence does pass.
	in := input()
	in.Fence = store.Fence{Owner: "run-9/1", Epoch: 5}
	if _, err := Reauthorize(t.Context(), f.st, in); err != nil {
		t.Fatalf("matching fence: %v", err)
	}
}

// TestReauthorizeLeaseChangedAfterRead: the lease changes hands after the read:
// the fence condition on STATE in the transaction rejects the write.
func TestReauthorizeLeaseChangedAfterRead(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	h := &hookStore{Store: f.st}
	h.afterGetState = func() {
		f.do(t, store.UpdateState(testPK, store.Fence{}, []store.Change{
			store.Set("leaseOwner", "run-2/1"), store.Set("leaseEpoch", int64(1)),
		}))
	}
	_, err := Reauthorize(t.Context(), h, input())
	if !errors.Is(err, ErrReauthorizeConflict) {
		t.Fatalf("err = %v, want ErrReauthorizeConflict", err)
	}
	if f.op(t).BaseGeneration != 12 {
		t.Fatal("rebased under a lease that changed")
	}
}

// TestReauthorizeBaseAheadIsIntegrityError: base > current is never reauthorized.
func TestReauthorizeBaseAheadIsIntegrityError(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 12, 14)
	_, err := Reauthorize(t.Context(), f.st, input())
	if !errors.Is(err, planner.ErrGenerationIntegrity) {
		t.Fatalf("err = %v, want ErrGenerationIntegrity", err)
	}
	if f.db.writes.Load() != 0 || f.op(t).BaseGeneration != 14 {
		t.Fatal("wrote on an integrity error")
	}
}

func TestReauthorizeOnlyPendingForwardDeploys(t *testing.T) {
	t.Parallel()
	key := model.Key{PK: testPK, SK: model.OpSK(testOpID)}
	for name, change := range map[string]store.Change{
		"blocked":   store.Set("status", model.OpBlocked),
		"succeeded": store.Set("status", model.OpSucceeded),
		"rolling":   store.Set("status", model.OpRollingBack),
		"rollback":  store.Set("direction", model.DirectionRollback),
		"onboard":   store.Set("kind", model.OpKindOnboard),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 13, 12)
			f.do(t, store.UpdateRow(key, 1, []store.Change{change}))
			f.db.writes.Store(0)
			_, err := Reauthorize(t.Context(), f.st, input())
			if !errors.Is(err, ErrNotReauthorizable) {
				t.Fatalf("err = %v, want ErrNotReauthorizable", err)
			}
			if f.db.writes.Load() != 0 {
				t.Fatal("wrote")
			}
		})
	}
}

// TestReauthorizeWithAdoptRecorded: an op that already has an adopt record can
// be reauthorized; both records stay intact.
func TestReauthorizeWithAdoptRecorded(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	f.do(t, store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, 1, []store.Change{
		store.Set("adoptActor", "otra"), store.Set("adoptReason", "adopt drift"),
	}))
	if _, err := Reauthorize(t.Context(), f.st, input()); err != nil {
		t.Fatalf("Reauthorize: %v", err)
	}
	got := f.op(t)
	if got.AdoptActor != "otra" || got.AdoptReason != "adopt drift" {
		t.Fatalf("adopt record changed: %+v", got)
	}
	if got.ReauthorizedBy != "nico" || got.ReauthorizedFromGeneration != 12 || got.BaseGeneration != 13 {
		t.Fatalf("op = %+v", got)
	}
}

// TestReauthorizeKeepsExistingReauthorizationRecord: a second reauthorization
// with another base (another deploy closed again) is refused and the first
// record stays.
func TestReauthorizeKeepsExistingReauthorizationRecord(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	if _, err := Reauthorize(t.Context(), f.st, input()); err != nil {
		t.Fatal(err)
	}
	f.do(t, store.UpdateState(testPK, store.Fence{}, []store.Change{store.Set("generation", int64(14))}))
	f.db.writes.Store(0)
	in := input()
	in.Actor = "otra"
	in.Reason = "second try"
	_, err := Reauthorize(t.Context(), f.st, in)
	if !errors.Is(err, ErrAuthorizationRecorded) {
		t.Fatalf("err = %v, want ErrAuthorizationRecorded", err)
	}
	got := f.op(t)
	if got.ReauthorizedBy != "nico" || got.ReauthorizedFromGeneration != 12 || got.BaseGeneration != 13 || f.db.writes.Load() != 0 {
		t.Fatalf("first record overwritten: %+v", got)
	}
}

func TestReauthorizeMissingRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	in := input()
	in.OpID = "op-nope"
	if _, err := Reauthorize(t.Context(), f.st, in); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing op: %v, want ErrNotFound", err)
	}
	in = input()
	in.PK = model.PartitionKey("1", "us-east-1", "other", "dev")
	if _, err := Reauthorize(t.Context(), f.st, in); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing state: %v, want ErrNotFound", err)
	}
}

// TestReauthorizeLeaseHalves: the fence must match owner AND epoch; one half
// right and the other wrong is rejected, with and without a lease in STATE.
func TestReauthorizeLeaseHalves(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	f.do(t, store.UpdateState(testPK, store.Fence{}, []store.Change{
		store.Set("leaseOwner", "run-9/1"), store.Set("leaseEpoch", int64(5)),
	}))
	f.db.writes.Store(0)
	for name, fence := range map[string]store.Fence{
		"owner only matches":  {Owner: "run-9/1", Epoch: 6},
		"epoch only matches":  {Owner: "run-8/1", Epoch: 5},
		"owner without epoch": {Owner: "run-9/1"},
		"epoch without owner": {Epoch: 5},
	} {
		in := input()
		in.Fence = fence
		if _, err := Reauthorize(t.Context(), f.st, in); !errors.Is(err, ErrLeaseMismatch) {
			t.Fatalf("%s: err = %v, want ErrLeaseMismatch", name, err)
		}
	}
	if f.db.writes.Load() != 0 || f.op(t).BaseGeneration != 12 {
		t.Fatal("wrote with a half-matching fence")
	}
}

// TestReauthorizeFenceClaimsLeaseWhenFree: STATE has no lease, the caller claims one.
func TestReauthorizeFenceClaimsLeaseWhenFree(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	in := input()
	in.Fence = store.Fence{Owner: "run-9/1", Epoch: 1}
	if _, err := Reauthorize(t.Context(), f.st, in); !errors.Is(err, ErrLeaseMismatch) {
		t.Fatalf("err = %v, want ErrLeaseMismatch", err)
	}
}

// TestReauthorizeTrimsReasonAndActor: surrounding whitespace is not stored.
func TestReauthorizeTrimsReasonAndActor(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 13, 12)
	in := input()
	in.Actor = "  nico \n"
	in.Reason = "\t why not  \n"
	if _, err := Reauthorize(t.Context(), f.st, in); err != nil {
		t.Fatal(err)
	}
	got := f.op(t)
	if got.ReauthorizedBy != "nico" || got.ReauthorizeReason != "why not" {
		t.Fatalf("stored %q / %q, want trimmed", got.ReauthorizedBy, got.ReauthorizeReason)
	}
}

// TestStalePackagePreparedBeforeAnotherDeployThenReauthorize: the package was
// prepared against N (manifest), another deploy raised the service to N+1; the
// op created with the manifest base is rejected with StalePackageError and
// passes after reauthorize. A second reauthorize is ErrAuthorizationRecorded.
func TestStalePackagePreparedBeforeAnotherDeployThenReauthorize(t *testing.T) {
	t.Parallel()
	n := int64(12)
	manifest := model.Manifest{BaseGeneration: &n}
	f := newFixture(t, 13, 0) // another deploy already raised STATE to 13
	base, _ := planner.ManifestBase(manifest, 13)
	f.do(t, store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, 1,
		[]store.Change{store.Set("baseGeneration", base)}))

	op := f.op(t)
	state, _ := f.st.GetState(t.Context(), testPK)
	if err := planner.CheckOpGeneration(op, state); !errors.Is(err, planner.ErrStalePackage) {
		t.Fatalf("err = %v, want StalePackageError", err)
	}
	if _, err := Reauthorize(t.Context(), f.st, input()); err != nil {
		t.Fatal(err)
	}
	op = f.op(t)
	if err := planner.CheckOpGeneration(op, state); err != nil {
		t.Fatalf("after reauthorize: %v", err)
	}
	f.do(t, store.UpdateState(testPK, store.Fence{}, []store.Change{store.Set("generation", int64(14))}))
	if _, err := Reauthorize(t.Context(), f.st, input()); !errors.Is(err, ErrAuthorizationRecorded) {
		t.Fatalf("second reauthorize: %v, want ErrAuthorizationRecorded", err)
	}
}

func TestReauthorizeSpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := newFixture(t, 13, 12)
	if _, err := Reauthorize(ctx, f.st, input()); err != nil {
		t.Fatal(err)
	}
	sp := rec.One(t, telemetry.SpanReauthorize)
	sp.RequireAttr(t, "deploy.command", "reauthorize")
	sp.RequireAttr(t, "deploy.op.id", testOpID)
	sp.RequireAttr(t, "deploy.generation.base", int64(13))
}

func TestReauthorizeSpanErrorClass(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := newFixture(t, 13, 12)
	if _, err := Reauthorize(ctx, f.st, input()); err != nil {
		t.Fatal(err)
	}
	if _, err := Reauthorize(ctx, f.st, ReauthorizeInput{PK: testPK, OpID: testOpID, Actor: "a", Reason: " "}); err == nil {
		t.Fatal("blank reason accepted")
	}
	f.do(t, store.UpdateState(testPK, store.Fence{}, []store.Change{store.Set("generation", int64(14))}))
	_, err := Reauthorize(ctx, f.st, input())
	if !errors.Is(err, ErrAuthorizationRecorded) {
		t.Fatal(err)
	}
	spans := rec.Named(telemetry.SpanReauthorize)
	if len(spans) != 3 {
		t.Fatalf("%d spans, want 3", len(spans))
	}
	spans[1].RequireError(t, telemetry.ClassValidation)
	spans[2].RequireError(t, telemetry.ClassConflict)
	// The refused second reauthorization still says which base the op carries.
	spans[2].RequireAttr(t, "deploy.generation.base", int64(13))
	spans[2].RequireAttr(t, "deploy.command", "reauthorize")
}

// TestReauthorizeSpanIntegrityIsUnknown: base > current is not a conflict.
func TestReauthorizeSpanIntegrityIsUnknown(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := newFixture(t, 12, 14)
	if _, err := Reauthorize(ctx, f.st, input()); !errors.Is(err, planner.ErrGenerationIntegrity) {
		t.Fatalf("err = %v", err)
	}
	sp := rec.One(t, telemetry.SpanReauthorize)
	sp.RequireError(t, telemetry.ClassUnknown)
	sp.RequireAttr(t, "deploy.generation.base", int64(14))
}

// TestReauthorizeSpanHasNoActorNorReason: free text never reaches the trace.
func TestReauthorizeSpanHasNoActorNorReason(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := newFixture(t, 13, 12)
	in := input()
	in.Actor = "SECRET-ACTOR-9f3a"
	in.Reason = "SECRET-REASON-77c1"
	if _, err := Reauthorize(ctx, f.st, in); err != nil {
		t.Fatal(err)
	}
	telemetrytest.AssertNoValue(t, rec, "SECRET-ACTOR-9f3a", "SECRET-REASON-77c1")
}
