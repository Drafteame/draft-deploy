package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// MaxTransactItems is the DynamoDB limit of operations in one TransactWriteItems.
const MaxTransactItems = 100

type writeKind int

const (
	writeCreate writeKind = iota + 1
	writeUpdate
	writeCheck
)

// Write is one conditional operation on one row. Build it with Create,
// UpdateRow, UpdateState or Check, then run it alone with Store.Do or with other
// writes, all or nothing, with Store.Transact. A Write is a plain value: it can
// be built once and run again (a retry after a transient error).
//
// Every Write carries its condition: there is no unconditional write in this
// package (race rule 1). A Write that cannot be built (unknown attribute, bad
// key) carries its ErrInvalidInput and fails when run, so constructors can be
// passed straight to Do and Transact.
type Write struct {
	kind  writeKind
	key   model.Key
	item  item // create
	expr  string
	cond  string
	names map[string]string
	vals  map[string]types.AttributeValue
	// own reports whether the row DynamoDB returned after a failed condition is
	// the result of this same write (race rule 4). nil means a failure is never
	// ours.
	own func(cur item) bool
	err error
}

func invalidWrite(err error) Write { return Write{err: err} }

// Create writes a new row only if no row with that key exists
// (attribute_not_exists(PK)). The row's SK must match its type (STATE,
// REQUEST#<hash>, OP#<id>, OP#<id>#FUNCTION#<fn>, OP#<id>#STEP#<n>).
//
// Own write: a Create that fails because the row exists succeeds idempotently
// when the existing row is exactly the row this call tried to write (a lost
// response of a Create that was applied). Anything else is ErrConditionFailed
// with the current row, which is how the loser of a race (two REQUEST#<hash>
// creations, two OP creations) learns who won.
func Create[R Row](row R) Write {
	key, _, err := keyOfRow(row)
	if err != nil {
		return invalidWrite(err)
	}
	it, err := marshalRow(row)
	if err != nil {
		return invalidWrite(err)
	}
	b := newBuilder()
	cond := fmt.Sprintf("attribute_not_exists(%s)", b.name(attrPK))
	return Write{
		kind: writeCreate, key: key, item: it,
		cond: cond, names: b.exprNames(), vals: b.exprValues(),
		own: func(cur item) bool { return cur != nil && reflect.DeepEqual(cur, it) },
	}
}

// UpdateRow updates an OP, FUNCTION or STEP row under optimistic control: it
// applies only if the row exists and its revision is expected (a missing
// revision counts as 0 on FUNCTION and STEP rows), and it increments revision by
// one in the same write. extra conditions are ANDed (for example "status is
// still INTENT").
//
// Counters are written with Set and the computed value, never with Incr or
// Remove alone: UpdateRow needs at least one Set and refuses Incr. Two writers on
// the same revision that only Incr (or only Remove) would both be reported as
// own writes (the own-write check has no value to compare) and one increment
// would be lost without a trace. Revision control, not Incr, orders the writers.
//
// Own write: on a failed condition, the write is ours when the returned row has
// revision == expected+1 AND every attribute this write sets has the value it
// set (and every attribute it removes is absent). Checking the values as well as
// the revision is what separates a lost response from losing a race: the loser
// of two writes that read the same revision also sees expected+1, but with the
// winner's values.
//
// Otherwise the error is ErrConditionFailed with the current row (nil Current,
// also ErrNotFound, if the row does not exist; nothing is created).
func UpdateRow(key model.Key, expected int64, changes []Change, extra ...Cond) Write {
	kind, err := checkKey(key)
	if err != nil {
		return invalidWrite(err)
	}
	if kind != kindOp && kind != kindFunction && kind != kindStep {
		return invalidWrite(fmt.Errorf("%w: UpdateRow is for OP, FUNCTION and STEP rows, not %s (use UpdateState for STATE; REQUEST rows are immutable)", ErrInvalidInput, kind))
	}
	if err := checkRowChanges(changes); err != nil {
		return invalidWrite(err)
	}
	if expected < 0 {
		return invalidWrite(fmt.Errorf("%w: negative revision %d", ErrInvalidInput, expected))
	}
	b := newBuilder()
	exists := fmt.Sprintf("attribute_exists(%s)", b.name(attrPK))
	rev, err := Eq(attrRevision, expected).render(b, kind)
	if err != nil {
		return invalidWrite(err)
	}
	cond, err := renderAll(b, kind, []string{exists, "(" + rev + ")"}, extra)
	if err != nil {
		return invalidWrite(err)
	}
	c, err := compileChanges(b, kind, changes, true)
	if err != nil {
		return invalidWrite(err)
	}
	next := expected + 1
	return Write{
		kind: writeUpdate, key: key, expr: c.expr,
		cond: cond, names: b.exprNames(), vals: b.exprValues(),
		own: func(cur item) bool {
			if cur == nil || intAttr(cur, attrRevision) != next {
				return false
			}
			for a, av := range c.set {
				if !reflect.DeepEqual(cur[a], av) {
					return false
				}
			}
			for a := range c.remove {
				if _, ok := cur[a]; ok {
					return false
				}
			}
			return true
		},
	}
}

// Fence is the lease identity a STATE write must still match: the owner and the
// epoch the caller believes are current. An empty Owner means "no owner" (the
// attribute is absent), which is how a free STATE looks before an acquire.
type Fence struct {
	Owner string
	Epoch int64
}

// UpdateState updates the STATE row of the service under fencing (race rule 1
// and the leaseEpoch protection): it applies only if the row exists and its
// leaseOwner and leaseEpoch are exactly fence (plus any extra conditions, for
// example availability or generation). A replaced process writes with an old
// fence and is rejected, whatever the expiry time says.
//
// To acquire or take over, pass the current identity as fence and Set the new
// leaseOwner and leaseEpoch (or Incr leaseEpoch); to renew, fence with your own
// identity and Set leaseExpiresAt; to release, Remove leaseOwner.
//
// Incr is allowed here (unlike UpdateRow) only when the write CHANGES the lease
// identity (acquire, takeover, release): the fence is then exclusive and an
// increment cannot be lost. In a write that KEEPS the identity, Incr is refused
// with ErrInvalidInput because it cannot be verified on replay: counters are
// written with Set and the computed value (S5: generation = base+1 with Set).
// Deltas must be >= 1 and leaseEpoch cannot be removed. A counter that must survive an own-write check
// (generation at close) should be written with Set and the computed value.
//
// Own write (one criterion for every STATE write): a failed condition is our own
// write if the returned row has the leaseOwner and leaseEpoch this write leaves
// (the fence's when it keeps the identity) AND every attribute it sets has its
// value AND every attribute it removes is absent. The identity alone is not
// enough: a release or close leaves the owner empty and keeps the epoch, an
// identity that names nobody, so another closer with the same fence would
// look like us. Incr is not verified; it is only for writes that change the
// identity to a unique one (acquire, takeover). Without at least one Set, a write
// that keeps the identity has nothing to compare and a failure is never ours.
func UpdateState(pk string, fence Fence, changes []Change, extra ...Cond) Write {
	key := model.Key{PK: pk, SK: model.SKState}
	if _, err := checkKey(key); err != nil {
		return invalidWrite(err)
	}
	if fence.Epoch < 0 {
		return invalidWrite(fmt.Errorf("%w: negative fence epoch %d", ErrInvalidInput, fence.Epoch))
	}
	b := newBuilder()
	exists := fmt.Sprintf("attribute_exists(%s)", b.name(attrPK))
	conds := append([]Cond{Eq(attrLeaseOwner, fence.Owner), Eq(attrLeaseEpoch, fence.Epoch)}, extra...)
	cond, err := renderAll(b, kindState, []string{exists}, conds)
	if err != nil {
		return invalidWrite(err)
	}
	c, err := compileChanges(b, kindState, changes, false)
	if err != nil {
		return invalidWrite(err)
	}
	if c.remove[attrLeaseEpoch] {
		return invalidWrite(fmt.Errorf("%w: leaseEpoch cannot be removed", ErrInvalidInput))
	}
	next := intendedIdentity(fence, c)
	w := Write{kind: writeUpdate, key: key, expr: c.expr, cond: cond, names: b.exprNames(), vals: b.exprValues()}
	if next == fence && len(c.incr) > 0 {
		return invalidWrite(fmt.Errorf("%w: a STATE write that keeps the lease identity cannot Incr (an Incr cannot be verified on replay): write counters with Set and the computed value", ErrInvalidInput))
	}
	// Own-write criterion, the same for every STATE write: the identity the write
	// leaves AND every Set holding its value AND every Remove absent. The
	// identity alone is not enough: a release or close leaves owner empty and
	// keeps the epoch, which names nobody. Incr is not verified, which is why it
	// is only for writes that change the identity to a unique one.
	if next == fence && len(c.set) == 0 {
		return w // nothing to compare: a failure is never ours
	}
	w.own = func(cur item) bool {
		if cur == nil || strAttr(cur, attrLeaseOwner) != next.Owner || intAttr(cur, attrLeaseEpoch) != next.Epoch {
			return false
		}
		for a, av := range c.set {
			if !reflect.DeepEqual(cur[a], av) {
				return false
			}
		}
		for a := range c.remove {
			if _, ok := cur[a]; ok {
				return false
			}
		}
		return true
	}
	return w
}

// checkRowChanges enforces the UpdateRow rule: at least one Set, no Incr.
func checkRowChanges(changes []Change) error {
	sets := 0
	for _, ch := range changes {
		switch ch.op {
		case opSet:
			sets++
		case opIncr:
			return fmt.Errorf("%w: UpdateRow does not take Incr (write counters with Set and the computed value)", ErrInvalidInput)
		}
	}
	if sets == 0 {
		return fmt.Errorf("%w: UpdateRow needs at least one Set", ErrInvalidInput)
	}
	return nil
}

// intendedIdentity is the lease identity the row has after the changes apply.
func intendedIdentity(f Fence, c compiled) Fence {
	next := f
	if c.remove[attrLeaseOwner] {
		next.Owner = ""
	} else if av, ok := c.set[attrLeaseOwner]; ok {
		next.Owner = strAttr(item{attrLeaseOwner: av}, attrLeaseOwner)
	}
	if av, ok := c.set[attrLeaseEpoch]; ok {
		next.Epoch = intAttr(item{attrLeaseEpoch: av}, attrLeaseEpoch)
	} else if n, ok := c.incr[attrLeaseEpoch]; ok {
		next.Epoch = f.Epoch + n
	}
	return next
}

// Check asserts a condition on a row without changing it. It is only valid
// inside Transact (DynamoDB ConditionCheck): use it to make a transaction depend
// on a row it does not write (for example STATE.generation while writing an OP).
// Unlike the writes it does not require the row to exist: use Exists to ask for it.
func Check(key model.Key, cond Cond) Write {
	kind, err := checkKey(key)
	if err != nil {
		return invalidWrite(err)
	}
	if cond.render == nil {
		return invalidWrite(fmt.Errorf("%w: zero Cond", ErrInvalidInput))
	}
	b := newBuilder()
	s, err := cond.render(b, kind)
	if err != nil {
		return invalidWrite(err)
	}
	return Write{kind: writeCheck, key: key, cond: s, names: b.exprNames(), vals: b.exprValues()}
}

// Do runs one write. It returns nil when the write was applied or was already
// applied by this same write (own write, see the constructors), *ConditionFailedError
// (errors.Is ErrConditionFailed) when the condition fails and the row is not ours,
// ErrInvalidInput for a write that could not be built, and the DynamoDB error,
// wrapped, for anything transient (also errors.Is ErrResultUnknown when the call
// may have been applied: a timeout or a 5xx). Do never retries.
func (s *Store) Do(ctx context.Context, w Write) error {
	_, err := s.DoInfo(ctx, w)
	return err
}

// DoInfo is Do plus what the write did, for the caller to annotate its own span
// (telemetry.DBInfo); the store emits no span of its own. When a lost response
// is recognised as an own write it also records the own_write_recognized event
// on the span in ctx.
func (s *Store) DoInfo(ctx context.Context, w Write) (WriteInfo, error) {
	if w.err != nil {
		return WriteInfo{}, w.err
	}
	info := WriteInfo{Items: 1}
	var err error
	switch w.kind {
	case writeCreate:
		err = s.gateWrite(ctx, func() error {
			_, e := s.db.PutItem(ctx, &dynamodb.PutItemInput{
				TableName:                           aws.String(s.table),
				Item:                                w.item,
				ConditionExpression:                 aws.String(w.cond),
				ExpressionAttributeNames:            w.names,
				ExpressionAttributeValues:           w.vals,
				ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
			})
			return e
		})
	case writeUpdate:
		err = s.gateWrite(ctx, func() error {
			_, e := s.db.UpdateItem(ctx, &dynamodb.UpdateItemInput{
				TableName:                           aws.String(s.table),
				Key:                                 keyItem(w.key),
				UpdateExpression:                    aws.String(w.expr),
				ConditionExpression:                 aws.String(w.cond),
				ExpressionAttributeNames:            w.names,
				ExpressionAttributeValues:           w.vals,
				ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
			})
			return e
		})
	case writeCheck:
		return WriteInfo{}, fmt.Errorf("%w: Check only works inside Transact", ErrInvalidInput)
	default:
		return WriteInfo{}, fmt.Errorf("%w: zero Write", ErrInvalidInput)
	}
	if err == nil {
		return info, nil
	}
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		if w.own != nil && w.own(ccf.Item) {
			info.OwnReplay = true
			recordOwnWrite(ctx)
			return info, nil
		}
		return info, &ConditionFailedError{Key: w.key, Current: ccf.Item}
	}
	return info, wrapWriteError(fmt.Sprintf("store: write %s %s", w.key.PK, w.key.SK), err)
}

// Transact runs the writes as one TransactWriteItems: all of them apply or none
// does (race rule 2: a change to STATE together with another row is one
// transaction). It refuses, with ErrInvalidInput and before calling DynamoDB, an
// empty list, more than MaxTransactItems writes, two writes on the same item and
// any write that could not be built.
//
// Result:
//   - nil: the transaction was applied, or it is a replay of one that was already
//     applied (own write, see below).
//   - *TransactionCanceledError (errors.Is ErrTransactionCanceled): a condition
//     failed; nothing was written. Reasons has the code and, for failed
//     conditions, the current row of every operation.
//   - any other error: transient or a DynamoDB rejection, wrapped; nothing is
//     known to have been written (a lost response is the ambiguous case, and the
//     caller's retry resolves it through the own-write check).
//
// Own write of a transaction: it is a replay of ours when every mutating
// operation is recognised by its per-write criterion against the row as it is
// (the row DynamoDB returned for a failed condition; for an operation that
// passed on the second attempt, a consistent read of its row), and every Check
// passed. A write that cannot be recognised (UpdateState that keeps the lease
// identity and sets nothing) makes the transaction not ours. A transaction is
// all-or-nothing, so that picture can only be the aftermath of our own applied
// transaction.
//
// If any reason is neither "None" nor "ConditionalCheckFailed" (TransactionConflict,
// ThrottlingError, ProvisionedThroughputExceeded, ValidationError, ...), the
// result is the wrapped, untyped DynamoDB error: a retryable reason is never
// reported as a lost race.
func (s *Store) Transact(ctx context.Context, ws ...Write) error {
	_, err := s.TransactInfo(ctx, ws...)
	return err
}

// TransactInfo is Transact plus what it did (Items = number of writes, OwnReplay
// when the transaction was recognised as a replay of our own), for the caller to
// annotate its span. Items is set once the transaction passed validation, also
// when DynamoDB then fails it. A recognised replay records the
// own_write_recognized event on the span in ctx.
func (s *Store) TransactInfo(ctx context.Context, ws ...Write) (WriteInfo, error) {
	if len(ws) == 0 {
		return WriteInfo{}, fmt.Errorf("%w: a transaction needs at least one write", ErrInvalidInput)
	}
	if len(ws) > MaxTransactItems {
		return WriteInfo{}, fmt.Errorf("%w: a transaction takes at most %d writes, got %d", ErrInvalidInput, MaxTransactItems, len(ws))
	}
	items := make([]types.TransactWriteItem, len(ws))
	seen := map[model.Key]int{}
	for i, w := range ws {
		if w.err != nil {
			return WriteInfo{}, fmt.Errorf("write %d: %w", i, w.err)
		}
		if prev, dup := seen[w.key]; dup {
			return WriteInfo{}, fmt.Errorf("%w: writes %d and %d both target %s %s", ErrInvalidInput, prev, i, w.key.PK, w.key.SK)
		}
		seen[w.key] = i
		ti, err := s.transactItem(w)
		if err != nil {
			return WriteInfo{}, fmt.Errorf("write %d: %w", i, err)
		}
		items[i] = ti
	}
	info := WriteInfo{Items: len(ws)}
	err := s.gateWrite(ctx, func() error {
		_, e := s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
		return e
	})
	if err == nil {
		return info, nil
	}
	var tce *types.TransactionCanceledException
	if !errors.As(err, &tce) || len(tce.CancellationReasons) != len(ws) {
		return info, wrapWriteError(fmt.Sprintf("store: transact %d writes", len(ws)), err)
	}
	reasons := make([]OpReason, len(ws))
	anyCondition := false
	for i, r := range tce.CancellationReasons {
		code := aws.ToString(r.Code)
		if code == "" {
			code = codeNone
		}
		reasons[i] = OpReason{Index: i, Key: ws[i].key, Code: code, Message: aws.ToString(r.Message), Item: r.Item}
		if code != codeNone && code != codeConditionalCheckFailed {
			// Throttling, a transaction conflict, a validation error: not a
			// verdict on the data, whatever the other reasons say. Retry.
			return info, &retryableCancelError{op: fmt.Sprintf("store: transact %d writes", len(ws)), err: err, class: cancelClass(tce.CancellationReasons)}
		}
		anyCondition = anyCondition || reasons[i].ConditionFailed()
	}
	if !anyCondition {
		return info, wrapWriteError(fmt.Sprintf("store: transact %d writes", len(ws)), err)
	}
	own, rerr := s.replayOfOurs(ctx, ws, reasons)
	if rerr != nil {
		// The transaction is known to be canceled and not applied; only the
		// check failed. Retryable, and never a lost response.
		return info, &wrappedError{op: fmt.Sprintf("store: transact %d writes (checking for our own replay)", len(ws)), err: rerr}
	}
	if own {
		info.OwnReplay = true
		recordOwnWrite(ctx)
		return info, nil
	}
	return info, &TransactionCanceledError{Reasons: reasons, Cause: err}
}

// replayOfOurs applies the own-write criterion to a canceled transaction. An
// operation that reports "None" passed its condition on the second attempt, so
// the row is read (consistently) and judged like a failed one: if it already
// holds this write's result, the write was applied before.
func (s *Store) replayOfOurs(ctx context.Context, ws []Write, reasons []OpReason) (bool, error) {
	for i, w := range ws {
		r := reasons[i]
		if w.kind == writeCheck {
			if r.ConditionFailed() {
				return false, nil
			}
			continue
		}
		if w.own == nil {
			return false, nil
		}
		cur := r.Item
		if !r.ConditionFailed() {
			out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
				TableName: aws.String(s.table), Key: keyItem(w.key), ConsistentRead: aws.Bool(true),
			})
			if err != nil {
				return false, err
			}
			cur = out.Item
		}
		if len(cur) == 0 || !w.own(cur) {
			return false, nil
		}
	}
	return true, nil
}

// transactItem renders one write as a TransactWriteItem.
func (s *Store) transactItem(w Write) (types.TransactWriteItem, error) {
	table := aws.String(s.table)
	allOld := types.ReturnValuesOnConditionCheckFailureAllOld
	switch w.kind {
	case writeCreate:
		return types.TransactWriteItem{Put: &types.Put{
			TableName: table, Item: w.item,
			ConditionExpression: aws.String(w.cond), ExpressionAttributeNames: w.names, ExpressionAttributeValues: w.vals,
			ReturnValuesOnConditionCheckFailure: allOld,
		}}, nil
	case writeUpdate:
		return types.TransactWriteItem{Update: &types.Update{
			TableName: table, Key: keyItem(w.key), UpdateExpression: aws.String(w.expr),
			ConditionExpression: aws.String(w.cond), ExpressionAttributeNames: w.names, ExpressionAttributeValues: w.vals,
			ReturnValuesOnConditionCheckFailure: allOld,
		}}, nil
	case writeCheck:
		return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
			TableName: table, Key: keyItem(w.key),
			ConditionExpression: aws.String(w.cond), ExpressionAttributeNames: w.names, ExpressionAttributeValues: w.vals,
			ReturnValuesOnConditionCheckFailure: allOld,
		}}, nil
	}
	return types.TransactWriteItem{}, fmt.Errorf("%w: zero Write", ErrInvalidInput)
}
