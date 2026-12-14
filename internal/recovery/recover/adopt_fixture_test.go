package recover

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	adoptBucket = "pkg-bucket"
	// adoptSecret is the value of an environment variable. It must never reach
	// DynamoDB, S3, a span or a log.
	adoptSecret = "ENVVALUE-9f3a1c77-do-not-persist"
	adoptActorS = "octocat-ACTOR-77"
	adoptWhy    = "REASON-base version deleted, adopting v8"
	adoptSvc    = "svc"
	adoptStage  = "dev"
	adoptAlias  = "live"
)

// adoptDB counts every call that reaches DynamoDB (reads and writes).
type adoptDB struct {
	awsapi.DynamoDB
	calls, writes atomic.Int64
}

func (c *adoptDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	c.calls.Add(1)
	return c.DynamoDB.GetItem(ctx, in, o...)
}

func (c *adoptDB) Query(ctx context.Context, in *dynamodb.QueryInput, o ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	c.calls.Add(1)
	return c.DynamoDB.Query(ctx, in, o...)
}

func (c *adoptDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	c.calls.Add(1)
	c.writes.Add(1)
	return c.DynamoDB.PutItem(ctx, in, o...)
}

func (c *adoptDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	c.calls.Add(1)
	c.writes.Add(1)
	return c.DynamoDB.UpdateItem(ctx, in, o...)
}

func (c *adoptDB) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, o ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	c.calls.Add(1)
	c.writes.Add(1)
	return c.DynamoDB.DeleteItem(ctx, in, o...)
}

func (c *adoptDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	c.calls.Add(1)
	c.writes.Add(1)
	return c.DynamoDB.TransactWriteItems(ctx, in, o...)
}

// adoptFn is one stable function whose alias serves `version`; rev makes the
// RevisionIds differ between two states of AWS.
func adoptFn(version, rev string) model.FunctionSnapshot {
	return model.FunctionSnapshot{
		Name: "svc-dev-api", Exists: true, RevisionID: "rf-" + rev, AliasName: adoptAlias, AliasRevID: "ra-" + rev,
		AliasRouting: map[string]float64{version: 1}, Versions: []string{"6", version}, State: "Active", LastUpdateStatus: "Successful",
		CodeSHA256: "code-" + version, PublishedCodeSHA256: "code-" + version,
		Published: model.PublishedConfig{
			Runtime: "provided.al2023", Handler: "bootstrap", MemoryMB: 128, TimeoutSec: 10,
			Env: map[string]string{"A": "1", "SECRET": adoptSecret}, EnvKeys: []string{"A", "SECRET"}, RevisionID: "rp-" + rev,
		},
	}
}

func adoptSnap(version, rev string) model.Snapshot {
	return model.Snapshot{Functions: map[string]model.FunctionSnapshot{"api": adoptFn(version, rev)}}
}

func cloneSnap(s model.Snapshot) model.Snapshot {
	out := model.Snapshot{Functions: map[string]model.FunctionSnapshot{}}
	for k, v := range s.Functions {
		out.Functions[k] = v
	}
	return out
}

// adoptAWS is the fake of what AWS holds, read through Observe. Before runs on
// every call, on a copy, so a test can make AWS move between two photos.
type adoptAWS struct {
	mu      sync.Mutex
	snap    model.Snapshot
	calls   int
	targets [][]observe.Target
	before  func(call int, s *model.Snapshot)
	err     error
}

func (a *adoptAWS) observe(_ context.Context, targets []observe.Target) (model.Snapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	a.targets = append(a.targets, targets)
	if a.err != nil {
		return model.Snapshot{}, a.err
	}
	s := cloneSnap(a.snap)
	if a.before != nil {
		a.before(a.calls, &s)
	}
	return s, nil
}

func (a *adoptAWS) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

type adoptFixture struct {
	t     *testing.T
	st    *store.Store
	db    *adoptDB
	clock *takeoverClock
	s3    *fakes.S3
	bl    *baseline.S3Baseline
	gh    *countingGitHub
	aws   *adoptAWS
	deps  AdoptDeps
	// base is the baseline of generation 3 (the alias serves v7).
	base    model.Snapshot
	baseRef baseline.Ref
	old     *store.Lease // exec-1 of run 4821/1, only for a blocked fixture
	sleeps  int
}

const adoptBaseGen = 3

// newAdoptFixture builds a service at generation 3 with its baseline in S3. AWS
// holds the drifted state (alias on v8). With blocked=true a deploy (op-X) was
// blocked for DRIFT by exec-1 (run 4821/1, completed in GitHub) and its lease is
// expired; otherwise the service is AVAILABLE.
func newAdoptFixture(t *testing.T, blocked bool) *adoptFixture {
	t.Helper()
	clock := &takeoverClock{t: time.UnixMilli(1_700_000_000_000)}
	db := &adoptDB{DynamoDB: fault.NewDynamoDB(testTable)}
	st, err := store.New(db, testTable, store.WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	s3 := fakes.NewS3(clock.Now)
	s3.CreateBucket(adoptBucket, false)
	f := &adoptFixture{t: t, st: st, db: db, clock: clock, s3: s3, bl: baseline.NewS3(s3, adoptBucket), gh: &countingGitHub{GitHub: fakes.NewGitHub()}}
	f.base = adoptSnap("7", "0")
	ctx := t.Context()
	if f.baseRef, err = f.bl.Put(ctx, adoptSvc, adoptStage, adoptBaseGen, f.base); err != nil {
		t.Fatal(err)
	}
	if err := st.Do(ctx, store.Create(model.State{
		Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: adoptBaseGen,
		BaselineRef: f.baseRef.URI, BaselineSHA256: f.baseRef.SHA256,
	})); err != nil {
		t.Fatal(err)
	}
	f.aws = &adoptAWS{snap: adoptSnap("8", "1")}
	f.deps = AdoptDeps{Store: st, Baseline: f.bl, Observe: f.aws.observe, Sleep: func(context.Context, time.Duration) error { f.sleeps++; return nil }}
	if blocked {
		f.blockByDrift()
	}
	f.db.calls.Store(0)
	f.db.writes.Store(0)
	return f
}

// blockByDrift leaves the service BLOCKED the way G1 does (recover.Block): op-X
// RUNNING blocked for DRIFT by exec-1, whose run GitHub says completed.
func (f *adoptFixture) blockByDrift() {
	f.t.Helper()
	ctx := f.t.Context()
	owner, err := store.NewOwner(4821, 1, "exec-1")
	if err != nil {
		f.t.Fatal(err)
	}
	if f.old, err = f.st.Acquire(ctx, testPK, owner, adoptBaseGen, testOpID); err != nil {
		f.t.Fatal(err)
	}
	if err := f.old.Transact(ctx,
		store.Create(model.Op{Key: model.Key{PK: testPK, SK: model.OpSK(testOpID)}, Kind: model.OpKindDeploy, Status: model.OpPending,
			Phase: model.PhaseObserving, Direction: model.DirectionForward, Revision: 1, BaseGeneration: adoptBaseGen,
			PackageRef: "s3://" + adoptBucket + "/packages/svc/dev/h1/manifest.json"}),
		store.Create(model.Step{Key: model.Key{PK: testPK, SK: model.StepSK(testOpID, 1)}, Kind: model.StepPreflight, Status: model.StepConfirmed, LeaseEpoch: 1}),
	); err != nil {
		f.t.Fatal(err)
	}
	if err := Block(ctx, f.st, f.old, BlockInput{OpID: testOpID, Reason: model.BlockDrift}); err != nil {
		f.t.Fatal(err)
	}
	f.clock.Advance(store.LeaseDuration + time.Second) // the process went silent
	f.gh.SetRun(takeoverRepo, 4821, 1, awsapi.RunCompleted)
}

// takeLease is what the command does for a BLOCKED service: the lease of a new
// owner (run 4822/1) through the primitive of takeover.
func (f *adoptFixture) takeLease(name string) *store.Lease {
	f.t.Helper()
	owner := f.owner(name)
	l, err := f.st.TakeOver(f.t.Context(), testPK, owner)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func (f *adoptFixture) owner(name string) store.Owner {
	f.t.Helper()
	o, err := store.NewOwner(4822, 1, name)
	if err != nil {
		f.t.Fatal(err)
	}
	return o
}

func (f *adoptFixture) input(l *store.Lease) AdoptInput {
	return AdoptInput{PK: testPK, Service: adoptSvc, Stage: adoptStage, Alias: adoptAlias, Actor: adoptActorS, Reason: adoptWhy, Lease: l}
}

func (f *adoptFixture) request() AdoptRequest {
	return AdoptRequest{
		PK: testPK, Service: adoptSvc, Stage: adoptStage, Alias: adoptAlias, Actor: adoptActorS, Reason: adoptWhy,
		Repo: takeoverRepo, Owner: f.owner("exec-2"), PollEvery: time.Second, WaitMax: 3 * time.Second,
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
}

func (f *adoptFixture) runDeps() AdoptRunDeps { return AdoptRunDeps{AdoptDeps: f.deps, GitHub: f.gh} }

func (f *adoptFixture) state() model.State {
	f.t.Helper()
	s, err := f.st.GetState(f.t.Context(), testPK)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *adoptFixture) op(id string) model.Op {
	f.t.Helper()
	o, err := f.st.GetOp(f.t.Context(), testPK, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return o
}

func (f *adoptFixture) steps(id string) []model.Step {
	f.t.Helper()
	s, err := f.st.ListSteps(f.t.Context(), testPK, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// nextBaselineStored reports whether a baseline other than the one of the base
// generation is in S3. The key is content-addressed, so it cannot be computed in
// advance: the fixture holds exactly one object (the base baseline) and anything
// more is a write of the next generation.
func (f *adoptFixture) nextBaselineStored() bool {
	return f.s3.ObjectCount(adoptBucket) > 1
}

// untouched fails when a write reached DynamoDB, a baseline of the next
// generation reached S3, or STATE moved.
func (f *adoptFixture) untouched(t *testing.T, wantAvail model.Availability) {
	t.Helper()
	if n := f.db.writes.Load(); n != 0 {
		t.Fatalf("%d DynamoDB writes, want none", n)
	}
	if f.nextBaselineStored() {
		t.Fatal("a baseline of the next generation was written")
	}
	if s := f.state(); s.Generation != adoptBaseGen || s.Availability != wantAvail || s.BaselineRef != f.baseRef.URI {
		t.Fatalf("STATE moved: %+v", s)
	}
}

// forbidStore fails the test on any call: a request that must be refused before
// anything is read.
type forbidStore struct {
	AdoptStore
	t *testing.T
}

func (s forbidStore) GetState(context.Context, string) (model.State, error) {
	s.t.Helper()
	s.t.Error("the store was read")
	return model.State{}, errors.New("forbidden")
}

// hookTx runs hook right before the first TransactInfo, to move the world between
// the reads and the write.
type hookTx struct {
	AdoptStore
	once sync.Once
	hook func()
}

func (h *hookTx) TransactInfo(ctx context.Context, ws ...store.Write) (store.WriteInfo, error) {
	h.once.Do(h.hook)
	return h.AdoptStore.TransactInfo(ctx, ws...)
}

// lostAnswer applies the first transaction and answers "result unknown".
type lostAnswer struct {
	AdoptStore
	n atomic.Int64
}

func (l *lostAnswer) TransactInfo(ctx context.Context, ws ...store.Write) (store.WriteInfo, error) {
	info, err := l.AdoptStore.TransactInfo(ctx, ws...)
	if l.n.Add(1) == 1 && err == nil {
		return info, errors.Join(store.ErrResultUnknown, errors.New("connection reset"))
	}
	return info, err
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
