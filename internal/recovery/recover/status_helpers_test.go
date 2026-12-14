package recover

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const statusTestTable = "state"

var statusTestNow = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

func statusTestClock() time.Time { return statusTestNow }

// statusTestPK is the partition of service "orders", stage "prod".
func statusTestPK(service, stage string) string {
	return model.PartitionKey("111111111111", "us-east-1", service, stage)
}

// statusEnv is a store over the in-memory DynamoDB fake of B2 and the scan
// fake, sharing the same rows.
type statusEnv struct {
	t    *testing.T
	ddb  *fault.DynamoDB
	scan *statusScanFake
	st   *store.Store
}

func newStatusEnv(t *testing.T) *statusEnv {
	t.Helper()
	ddb := fault.NewDynamoDB(statusTestTable)
	st, err := store.New(ddb, statusTestTable, store.WithClock(statusTestClock))
	if err != nil {
		t.Fatal(err)
	}
	return &statusEnv{t: t, ddb: ddb, scan: &statusScanFake{table: statusTestTable}, st: st}
}

// put writes rows through the store and mirrors them in the scan fake.
func (e *statusEnv) put(rows ...any) {
	e.t.Helper()
	for _, r := range rows {
		var w store.Write
		switch v := r.(type) {
		case model.State:
			w = store.Create(v)
		case model.Op:
			w = store.Create(v)
		case model.Step:
			w = store.Create(v)
		default:
			e.t.Fatalf("unsupported row %T", r)
		}
		if err := e.st.Do(e.t.Context(), w); err != nil {
			e.t.Fatal(err)
		}
		it, err := attributevalue.MarshalMap(r)
		if err != nil {
			e.t.Fatal(err)
		}
		e.scan.items = append(e.scan.items, it)
	}
}

func statusTestState(pk string, av model.Availability, op string) model.State {
	return model.State{Key: model.Key{PK: pk, SK: model.SKState}, Availability: av, Generation: 7, ActiveOperationID: op}
}

func statusTestOp(pk, id string, status model.OpStatus) model.Op {
	return model.Op{
		Key: model.Key{PK: pk, SK: model.OpSK(id)}, Kind: model.OpKindDeploy, Status: status,
		Phase: model.PhaseUpdatingCode, Direction: model.DirectionForward, Revision: 1, BaseGeneration: 7,
		PackageRef: "s3://pkg/" + id + "/manifest.json",
	}
}

func statusTestStep(pk, op string, n int64, kind model.StepKind, st model.StepStatus) model.Step {
	return model.Step{Key: model.Key{PK: pk, SK: model.StepSK(op, n)}, Kind: kind, Status: st, LeaseEpoch: 1}
}

// statusScanFake evaluates Scan like DynamoDB: Limit counts the items EVALUATED
// per page and applies before the filter, so a page can be empty and still
// carry LastEvaluatedKey; ConsistentRead is recorded; the filter is parsed from
// aliases only.
type statusScanFake struct {
	table    string
	items    []map[string]types.AttributeValue
	pageSize int

	mu    sync.Mutex
	calls []*dynamodb.ScanInput
}

var statusAliasToken = regexp.MustCompile(`^([#:][A-Za-z0-9_]+|=|AND)$`)

func (f *statusScanFake) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *in
	f.calls = append(f.calls, &cp)
	if in.TableName == nil || *in.TableName != f.table {
		return nil, fmt.Errorf("ResourceNotFoundException: table %v", in.TableName)
	}
	terms, err := statusParseFilter(in)
	if err != nil {
		return nil, err
	}
	start := 0
	if len(in.ExclusiveStartKey) > 0 {
		for i, it := range f.items {
			if statusSameKey(it, in.ExclusiveStartKey) {
				start = i + 1
			}
		}
	}
	limit := f.pageSize
	if in.Limit != nil && (limit == 0 || int(*in.Limit) < limit) {
		limit = int(*in.Limit)
	}
	out := &dynamodb.ScanOutput{}
	evaluated := 0
	for i := start; i < len(f.items); i++ {
		if limit > 0 && evaluated == limit {
			break
		}
		evaluated++
		it := f.items[i]
		if limit > 0 && evaluated == limit {
			out.LastEvaluatedKey = map[string]types.AttributeValue{"PK": it["PK"], "SK": it["SK"]}
		}
		if statusMatches(it, terms) {
			out.Items = append(out.Items, it)
		}
	}
	out.ScannedCount = int32(evaluated)
	return out, nil
}

type statusTerm struct {
	attr string
	val  types.AttributeValue
}

func statusParseFilter(in *dynamodb.ScanInput) ([]statusTerm, error) {
	expr := ""
	if in.FilterExpression != nil {
		expr = *in.FilterExpression
	}
	var terms []statusTerm
	toks := strings.Fields(expr)
	for _, tk := range toks {
		if !statusAliasToken.MatchString(tk) {
			return nil, fmt.Errorf("ValidationException: %q is not an alias; every attribute must use #names and :values", tk)
		}
	}
	for i := 0; i < len(toks); i += 4 {
		if i+2 >= len(toks) || toks[i+1] != "=" || (i+3 < len(toks) && toks[i+3] != "AND") {
			return nil, fmt.Errorf("ValidationException: unsupported filter %q", expr)
		}
		name, ok := in.ExpressionAttributeNames[toks[i]]
		if !ok {
			return nil, fmt.Errorf("ValidationException: undefined name %s", toks[i])
		}
		val, ok := in.ExpressionAttributeValues[toks[i+2]]
		if !ok {
			return nil, fmt.Errorf("ValidationException: undefined value %s", toks[i+2])
		}
		terms = append(terms, statusTerm{name, val})
	}
	return terms, nil
}

func statusMatches(it map[string]types.AttributeValue, terms []statusTerm) bool {
	for _, t := range terms {
		got, ok := it[t.attr]
		if !ok {
			return false
		}
		g, ok1 := got.(*types.AttributeValueMemberS)
		w, ok2 := t.val.(*types.AttributeValueMemberS)
		if !ok1 || !ok2 || g.Value != w.Value {
			return false
		}
	}
	return true
}

func statusSameKey(it, key map[string]types.AttributeValue) bool {
	return statusStr(it["PK"]) == statusStr(key["PK"]) && statusStr(it["SK"]) == statusStr(key["SK"])
}

func statusStr(v types.AttributeValue) string {
	if s, ok := v.(*types.AttributeValueMemberS); ok {
		return s.Value
	}
	return ""
}

// statusCombo is a DynamoDB client that can also Scan, like *dynamodb.Client.
type statusCombo struct {
	awsapi.DynamoDB
	*statusScanFake
}

// statusTestLease is the reservation of S2 reduced to what cancel needs, built
// on the real conditional primitives of the store so the fence and the
// expiry condition are really evaluated.
type statusTestLease struct {
	st       *store.Store
	mu       sync.Mutex
	acquires int
	releases int
}

func (l *statusTestLease) Acquire(ctx context.Context, pk, owner, runID string) (store.Fence, error) {
	l.mu.Lock()
	l.acquires++
	l.mu.Unlock()
	cur, err := l.st.GetState(ctx, pk)
	if err != nil {
		return store.Fence{}, err
	}
	now := l.st.NowMillis()
	old := store.Fence{Owner: cur.LeaseOwner, Epoch: cur.LeaseEpoch}
	err = l.st.Do(ctx, store.UpdateState(pk, old, []store.Change{
		store.Set("leaseOwner", owner),
		store.Incr("leaseEpoch", 1),
		store.Set("leaseExpiresAt", now+5*60*1000),
		store.Set("leaseRunId", runID),
	}, store.Or(store.NotExists("leaseOwner"), store.Lt("leaseExpiresAt", now))))
	if err != nil {
		return store.Fence{}, err
	}
	return store.Fence{Owner: owner, Epoch: cur.LeaseEpoch + 1}, nil
}

func (l *statusTestLease) Release(ctx context.Context, pk string, f store.Fence) error {
	l.mu.Lock()
	l.releases++
	l.mu.Unlock()
	return l.st.Do(ctx, store.UpdateState(pk, f, []store.Change{
		store.Remove("leaseOwner"), store.Remove("leaseRunId"), store.Remove("leaseExpiresAt"),
	}))
}

// statusReadRecorder counts reads and the ones that are not consistent.
type statusReadRecorder struct {
	awsapi.DynamoDB
	reads, inconsistent int
}

func (r *statusReadRecorder) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	r.reads++
	if in.ConsistentRead == nil || !*in.ConsistentRead {
		r.inconsistent++
	}
	return r.DynamoDB.GetItem(ctx, in, o...)
}

func (r *statusReadRecorder) Query(ctx context.Context, in *dynamodb.QueryInput, o ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	r.reads++
	if in.ConsistentRead == nil || !*in.ConsistentRead {
		r.inconsistent++
	}
	return r.DynamoDB.Query(ctx, in, o...)
}

func newStatusStoreOver(t *testing.T, db awsapi.DynamoDB) *store.Store {
	t.Helper()
	st, err := store.New(db, statusTestTable, store.WithClock(statusTestClock))
	if err != nil {
		t.Fatal(err)
	}
	return st
}
