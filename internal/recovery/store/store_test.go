package store

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const testTable = "draft_deploy_state"

// testSHA is a valid commit SHA for model.Op.ReleaseSHA (contract-14).
const testSHA = "0123456789abcdef0123456789abcdef01234567"

var testPK = model.PartitionKey("123456789012", "us-east-1", "platform-test", "dev")

// guardDB wraps the DynamoDB fake and fails the test when the store breaks a
// rule that is visible in the request: a write without a condition (rule 1), a
// conditional write that does not ask for the current row back (rule 4), or a
// read without ConsistentRead (rule 3). It also counts calls.
type guardDB struct {
	t     *testing.T
	inner awsapi.DynamoDB

	mu    sync.Mutex
	calls int
	reads int
}

func (g *guardDB) count(read bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	if read {
		g.reads++
	}
}

func (g *guardDB) Calls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func (g *guardDB) Reads() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reads
}

func (g *guardDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	g.count(true)
	if in.ConsistentRead == nil || !*in.ConsistentRead {
		g.t.Errorf("GetItem without ConsistentRead: true")
	}
	return g.inner.GetItem(ctx, in, o...)
}

func (g *guardDB) Query(ctx context.Context, in *dynamodb.QueryInput, o ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	g.count(true)
	if in.ConsistentRead == nil || !*in.ConsistentRead {
		g.t.Errorf("Query without ConsistentRead: true")
	}
	return g.inner.Query(ctx, in, o...)
}

func (g *guardDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	g.count(false)
	g.checkWrite("PutItem", in.ConditionExpression != nil && *in.ConditionExpression != "", string(in.ReturnValuesOnConditionCheckFailure))
	return g.inner.PutItem(ctx, in, o...)
}

func (g *guardDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	g.count(false)
	g.checkWrite("UpdateItem", in.ConditionExpression != nil && *in.ConditionExpression != "", string(in.ReturnValuesOnConditionCheckFailure))
	return g.inner.UpdateItem(ctx, in, o...)
}

func (g *guardDB) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, o ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	g.count(false)
	g.t.Errorf("DeleteItem: the store never deletes rows")
	return g.inner.DeleteItem(ctx, in, o...)
}

func (g *guardDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	g.count(false)
	for i, ti := range in.TransactItems {
		switch {
		case ti.Put != nil:
			g.checkWrite("transact Put", ti.Put.ConditionExpression != nil && *ti.Put.ConditionExpression != "", string(ti.Put.ReturnValuesOnConditionCheckFailure))
		case ti.Update != nil:
			g.checkWrite("transact Update", ti.Update.ConditionExpression != nil && *ti.Update.ConditionExpression != "", string(ti.Update.ReturnValuesOnConditionCheckFailure))
		case ti.ConditionCheck != nil:
			g.checkWrite("transact ConditionCheck", ti.ConditionCheck.ConditionExpression != nil, string(ti.ConditionCheck.ReturnValuesOnConditionCheckFailure))
		default:
			g.t.Errorf("transact item %d is neither Put, Update nor ConditionCheck (unconditional Delete?)", i)
		}
	}
	return g.inner.TransactWriteItems(ctx, in, o...)
}

func (g *guardDB) checkWrite(op string, hasCond bool, returnValues string) {
	g.t.Helper()
	if !hasCond {
		g.t.Errorf("%s without ConditionExpression: every write must be conditional", op)
	}
	if returnValues != "ALL_OLD" {
		g.t.Errorf("%s without ReturnValuesOnConditionCheckFailure=ALL_OLD (got %q)", op, returnValues)
	}
}

var testNow = time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

// newLostStore returns a Store whose next write (after arm) is applied and then
// answers with an ambiguous timeout, or with the answer of a retry (sdkRetry).
func newLostStore(t *testing.T, sdkRetry bool) (*Store, *lostResponseDB) {
	t.Helper()
	lost := &lostResponseDB{DynamoDB: fakeddb.NewDynamoDB(testTable), sdkRetry: sdkRetry}
	s, err := New(&guardDB{t: t, inner: lost}, testTable, WithClock(func() time.Time { return testNow }))
	if err != nil {
		t.Fatal(err)
	}
	return s, lost
}

// newTestStore returns a Store over the guarded fake, and the fake to inspect it.
func newTestStore(t *testing.T) (*Store, *fakeddb.DynamoDB, *guardDB) {
	t.Helper()
	fake := fakeddb.NewDynamoDB(testTable)
	g := &guardDB{t: t, inner: fake}
	s, err := New(g, testTable, WithClock(func() time.Time { return testNow }))
	if err != nil {
		t.Fatal(err)
	}
	return s, fake, g
}

// mustDo runs a write that must succeed.
func mustDo(t *testing.T, s *Store, w Write) {
	t.Helper()
	if err := s.Do(t.Context(), w); err != nil {
		t.Fatalf("Do: %v", err)
	}
}

func testOp(id string, rev int64, status model.OpStatus) model.Op {
	return model.Op{
		Key:       model.Key{PK: testPK, SK: model.OpSK(id)},
		Kind:      model.OpKindDeploy,
		Status:    status,
		Direction: model.DirectionForward,
		Revision:  rev,
	}
}

func testStep(opID string, n int64, status model.StepStatus) model.Step {
	return model.Step{
		Key:        model.Key{PK: testPK, SK: model.StepSK(opID, n)},
		Kind:       model.StepUpdateAlias,
		Status:     status,
		LeaseEpoch: 4,
	}
}

func testState(owner string, epoch int64) model.State {
	return model.State{
		Key:            model.Key{PK: testPK, SK: model.SKState},
		Availability:   model.AvailabilityBusy,
		Generation:     12,
		LeaseOwner:     owner,
		LeaseEpoch:     epoch,
		LeaseExpiresAt: testNow.UnixMilli() + 300000,
		LeaseRunID:     "4821/1",
	}
}

// timeoutErr is an ambiguous client error: the caller cannot tell whether the call applied.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var _ net.Error = timeoutErr{}

// lostResponseDB applies the first write call and returns an ambiguous timeout.
// With sdkRetry it emulates the SDK retrying the same request instead, so the
// store sees the answer of the second, now conditionally failing, attempt.
type lostResponseDB struct {
	awsapi.DynamoDB
	sdkRetry bool

	mu    sync.Mutex
	armed bool
	lost  bool
}

// arm makes the next write call lose its response.
func (l *lostResponseDB) arm() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.armed = true
}

func (l *lostResponseDB) first() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.armed || l.lost {
		return false
	}
	l.lost = true
	return true
}

func (l *lostResponseDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	out, err := l.DynamoDB.PutItem(ctx, in, o...)
	if err != nil || !l.first() {
		return out, err
	}
	if l.sdkRetry {
		return l.DynamoDB.PutItem(ctx, in, o...)
	}
	return nil, timeoutErr{}
}

func (l *lostResponseDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	out, err := l.DynamoDB.UpdateItem(ctx, in, o...)
	if err != nil || !l.first() {
		return out, err
	}
	if l.sdkRetry {
		return l.DynamoDB.UpdateItem(ctx, in, o...)
	}
	return nil, timeoutErr{}
}

func (l *lostResponseDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	out, err := l.DynamoDB.TransactWriteItems(ctx, in, o...)
	if err != nil || !l.first() {
		return out, err
	}
	if l.sdkRetry {
		return l.DynamoDB.TransactWriteItems(ctx, in, o...)
	}
	return nil, timeoutErr{}
}

func TestNewValidatesInput(t *testing.T) {
	t.Parallel()
	if _, err := New(nil, testTable); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("nil client: err = %v, want ErrInvalidInput", err)
	}
	if _, err := New(fakeddb.NewDynamoDB(testTable), ""); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("empty table: err = %v, want ErrInvalidInput", err)
	}
}

func TestClockIsInjected(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	if got, want := s.NowMillis(), testNow.UnixMilli(); got != want {
		t.Fatalf("NowMillis = %d, want %d", got, want)
	}
	if !s.Now().Equal(testNow) {
		t.Fatalf("Now = %v, want %v", s.Now(), testNow)
	}
}

func TestReadsAreConsistentAndTyped(t *testing.T) {
	t.Parallel()
	s, _, g := newTestStore(t)
	ctx := t.Context()
	st := testState("exec-1", 4)
	op := testOp("op-X", 1, model.OpRunning)
	mustDo(t, s, Create(st))
	mustDo(t, s, Create(op))
	mustDo(t, s, Create(model.Request{Key: model.Key{PK: testPK, SK: model.RequestSK("h1")}, OperationID: "op-X"}))
	mustDo(t, s, Create(model.FunctionRow{Key: model.Key{PK: testPK, SK: model.FunctionSK("op-X", "api")}, Classification: model.ClassCodeOnly}))
	mustDo(t, s, Create(testStep("op-X", 1, model.StepIntent)))

	gotState, err := s.GetState(ctx, testPK)
	if err != nil || gotState != st {
		t.Fatalf("GetState = %+v, %v; want %+v", gotState, err, st)
	}
	if got, err := s.GetOp(ctx, testPK, "op-X"); err != nil || got != op {
		t.Fatalf("GetOp = %+v, %v", got, err)
	}
	if got, err := s.GetRequest(ctx, testPK, "h1"); err != nil || got.OperationID != "op-X" {
		t.Fatalf("GetRequest = %+v, %v", got, err)
	}
	if got, err := s.GetFunction(ctx, testPK, "op-X", "api"); err != nil || got.Classification != model.ClassCodeOnly {
		t.Fatalf("GetFunction = %+v, %v", got, err)
	}
	if got, err := s.GetStep(ctx, testPK, "op-X", 1); err != nil || got.Status != model.StepIntent {
		t.Fatalf("GetStep = %+v, %v", got, err)
	}
	if g.Reads() != 5 {
		t.Fatalf("reads = %d, want 5 (the guard fails any read without ConsistentRead)", g.Reads())
	}
}

func TestReadsReturnNotFoundAndRejectBadInput(t *testing.T) {
	t.Parallel()
	s, _, g := newTestStore(t)
	ctx := t.Context()
	if _, err := s.GetState(ctx, testPK); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetState on empty table: err = %v, want ErrNotFound", err)
	}
	if _, err := s.GetOp(ctx, testPK, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetOp: err = %v, want ErrNotFound", err)
	}
	before := g.Calls()
	if _, err := s.GetStep(ctx, testPK, "op-X", 0); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("GetStep(0): err = %v, want ErrInvalidInput (steps start at 1)", err)
	}
	if _, err := s.GetState(ctx, ""); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("GetState(empty pk): err = %v, want ErrInvalidInput", err)
	}
	if _, err := s.ListSteps(ctx, "not-a-pk", "op-X"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("ListSteps(bad pk): err = %v, want ErrInvalidInput", err)
	}
	if g.Calls() != before {
		t.Errorf("invalid reads reached DynamoDB")
	}
}

func TestListStepsIsOrderedPagedAndScopedToOneOp(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	s.pageSize = 2
	for _, n := range []int64{10, 2, 1, 3, 11} {
		mustDo(t, s, Create(testStep("op-X", n, model.StepConfirmed)))
	}
	mustDo(t, s, Create(testStep("op-Y", 1, model.StepConfirmed)))
	mustDo(t, s, Create(testOp("op-X", 1, model.OpRunning)))
	mustDo(t, s, Create(model.FunctionRow{Key: model.Key{PK: testPK, SK: model.FunctionSK("op-X", "api")}, Classification: model.ClassNoop}))

	steps, err := s.ListSteps(t.Context(), testPK, "op-X")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, st := range steps {
		got = append(got, st.SK)
	}
	want := []string{model.StepSK("op-X", 1), model.StepSK("op-X", 2), model.StepSK("op-X", 3), model.StepSK("op-X", 10), model.StepSK("op-X", 11)}
	if len(got) != len(want) {
		t.Fatalf("ListSteps = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ListSteps = %v, want %v", got, want)
		}
	}
	fns, err := s.ListFunctions(t.Context(), testPK, "op-X")
	if err != nil || len(fns) != 1 || fns[0].Classification != model.ClassNoop {
		t.Fatalf("ListFunctions = %+v, %v", fns, err)
	}
}
