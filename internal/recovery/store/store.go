package store

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Store is the DynamoDB access layer: one table, one partition per service and
// stage. S1 gives it the conditional primitives; S2, S3, S5 and S7 add their
// methods in their own files of this package.
//
// A Store is safe for concurrent use.
type Store struct {
	db       awsapi.DynamoDB
	table    string
	now      func() time.Time
	pageSize int32 // Query Limit; 0 means DynamoDB's default (tests shrink it)
	// writeGate is the in-process write gate (contract-15): a semaphore of 1 around every
	// DynamoDB write of this process (steps, OP, FUNCTION, REQUEST, STATE and the lease renewal).
	// Concurrent transactions that include the same item (the STATE row every fenced write
	// checks) cancel each other in DynamoDB, so with several lanes the process serializes its
	// own writers instead of retrying conflicts it caused. Only the call itself is inside the
	// gate: a retry wait, a read and the building of the write are not. No schema change.
	writeGate chan struct{}
}

// Option configures New.
type Option func(*Store)

// WithClock injects the clock (default time.Now). Everything that stamps a time
// goes through Store.NowMillis, so tests never sleep.
func WithClock(now func() time.Time) Option {
	return func(s *Store) {
		if now != nil {
			s.now = now
		}
	}
}

// New returns a Store over the table. It returns ErrInvalidInput for a nil
// client or an empty table name.
func New(db awsapi.DynamoDB, table string, opts ...Option) (*Store, error) {
	if db == nil || table == "" {
		return nil, fmt.Errorf("%w: store needs a DynamoDB client and a table name", ErrInvalidInput)
	}
	s := &Store{db: db, table: table, now: time.Now, writeGate: make(chan struct{}, 1)}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// Now returns the current time of the injected clock.
func (s *Store) Now() time.Time { return s.now() }

// NowMillis returns the current time as epoch milliseconds (UTC), the format of
// every time compared in a condition (see CONTRACTS.md, Conventions).
func (s *Store) NowMillis() int64 { return s.now().UnixMilli() }

// Reads. Every read goes through the primitives below with ConsistentRead: true
// (rule 3: reads that decide anything are strongly consistent). There is no
// eventually consistent read in this package.

// GetState reads the STATE row of a service/stage (PK as returned by
// model.PartitionKey). ErrNotFound when the service was never registered.
func (s *Store) GetState(ctx context.Context, pk string) (model.State, error) {
	return getRow[model.State](ctx, s, model.Key{PK: pk, SK: model.SKState})
}

// GetRequest reads REQUEST#<hash>.
func (s *Store) GetRequest(ctx context.Context, pk, hash string) (model.Request, error) {
	return getRow[model.Request](ctx, s, model.Key{PK: pk, SK: model.RequestSK(hash)})
}

// GetOp reads OP#<id>.
func (s *Store) GetOp(ctx context.Context, pk, opID string) (model.Op, error) {
	return getRow[model.Op](ctx, s, model.Key{PK: pk, SK: model.OpSK(opID)})
}

// GetFunction reads OP#<id>#FUNCTION#<fn>.
func (s *Store) GetFunction(ctx context.Context, pk, opID, fn string) (model.FunctionRow, error) {
	return getRow[model.FunctionRow](ctx, s, model.Key{PK: pk, SK: model.FunctionSK(opID, fn)})
}

// GetStep reads OP#<id>#STEP#<n>; n starts at 1.
func (s *Store) GetStep(ctx context.Context, pk, opID string, n int64) (model.Step, error) {
	if n < 1 {
		return model.Step{}, fmt.Errorf("%w: step numbers start at 1, got %d", ErrInvalidInput, n)
	}
	return getRow[model.Step](ctx, s, model.Key{PK: pk, SK: model.StepSK(opID, n)})
}

// ListSteps returns every step of an operation in numeric order.
func (s *Store) ListSteps(ctx context.Context, pk, opID string) ([]model.Step, error) {
	return queryPrefix[model.Step](ctx, s, pk, model.StepPrefix(opID))
}

// ListFunctions returns every function row of an operation, ordered by SK.
func (s *Store) ListFunctions(ctx context.Context, pk, opID string) ([]model.FunctionRow, error) {
	return queryPrefix[model.FunctionRow](ctx, s, pk, model.FunctionPrefix(opID))
}

// getRow reads one row with ConsistentRead and decodes it.
func getRow[T any](ctx context.Context, s *Store, key model.Key) (T, error) {
	var zero T
	if _, err := checkKey(key); err != nil {
		return zero, err
	}
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		Key:            keyItem(key),
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return zero, fmt.Errorf("store: get %s %s: %w", key.PK, key.SK, err)
	}
	if len(out.Item) == 0 {
		return zero, fmt.Errorf("%w: %s %s", ErrNotFound, key.PK, key.SK)
	}
	var row T
	if err := unmarshalRow(out.Item, &row); err != nil {
		return zero, err
	}
	return row, nil
}

// queryPrefix reads every row of the partition whose SK begins with prefix,
// following LastEvaluatedKey, with ConsistentRead.
func queryPrefix[T any](ctx context.Context, s *Store, pk, prefix string) ([]T, error) {
	return queryPrefixFilter[T](ctx, s, pk, prefix, nil)
}

// queryPrefixFilter is queryPrefix with an optional server-side filter: filter
// receives the expression builder and returns the FilterExpression ("" for none).
// The filter reduces what comes back, not what is read (RCUs are per item read).
func queryPrefixFilter[T any](ctx context.Context, s *Store, pk, prefix string, filter func(b *builder) string) ([]T, error) {
	if _, err := checkKey(model.Key{PK: pk, SK: model.SKState}); err != nil {
		return nil, err
	}
	b := newBuilder()
	cond := fmt.Sprintf("%s = %s AND begins_with(%s, %s)",
		b.name(attrPK), b.value(&types.AttributeValueMemberS{Value: pk}),
		b.name(attrSK), b.value(&types.AttributeValueMemberS{Value: prefix}))
	var filterExpr *string
	if filter != nil {
		if f := filter(b); f != "" {
			filterExpr = aws.String(f)
		}
	}
	in := &dynamodb.QueryInput{
		FilterExpression:          filterExpr,
		TableName:                 aws.String(s.table),
		KeyConditionExpression:    aws.String(cond),
		ExpressionAttributeNames:  b.names,
		ExpressionAttributeValues: b.values,
		ConsistentRead:            aws.Bool(true),
	}
	if s.pageSize > 0 {
		in.Limit = aws.Int32(s.pageSize)
	}
	var rows []T
	for {
		out, err := s.db.Query(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("store: query %s %s*: %w", pk, prefix, err)
		}
		for _, it := range out.Items {
			var row T
			if err := unmarshalRow(it, &row); err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
		if len(out.LastEvaluatedKey) == 0 {
			return rows, nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}

// gateWrite runs one DynamoDB write call inside the write gate. It waits for its turn
// without looking at ctx: the wait lasts at most one other write, which the client bounds
// with the same cancellation, and a write whose context ended is then sent (and refused by
// the client) exactly as it was before the gate, so the behavior of a canceled step does not
// depend on who holds the gate.
func (s *Store) gateWrite(ctx context.Context, call func() error) error {
	if s.writeGate == nil { // a test that stands for several processes with one Store (race_test.go)
		return call()
	}
	s.writeGate <- struct{}{}
	defer func() { <-s.writeGate }()
	return call()
}
