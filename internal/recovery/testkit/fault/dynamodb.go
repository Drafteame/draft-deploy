package fault

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

var _ awsapi.DynamoDB = (*DynamoDB)(nil)

// DynamoDB is an in-memory fake of one table (string hash key PK, string range
// key SK) that satisfies awsapi.DynamoDB. See the package documentation for what
// it models. It is safe for concurrent use.
type DynamoDB struct {
	table string

	// Now is the clock used to expire ClientRequestTokens; tests replace it.
	Now func() time.Time

	mu     sync.Mutex
	items  map[string]attrs // keyed by pk + "\x00" + sk
	tokens map[string]token // ClientRequestTokens already applied
}

// tokenTTL is how long DynamoDB remembers a ClientRequestToken.
const tokenTTL = 10 * time.Minute

type token struct {
	fingerprint string
	at          time.Time
}

// NewDynamoDB returns an empty fake for the named table. Calls naming another
// table fail with ResourceNotFoundException.
func NewDynamoDB(table string) *DynamoDB {
	return &DynamoDB{table: table, items: map[string]attrs{}, tokens: map[string]token{}, Now: time.Now}
}

// Get returns a copy of the item with the given keys, for assertions in tests.
func (d *DynamoDB) Get(pk, sk string) (map[string]types.AttributeValue, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	it, ok := d.items[pk+"\x00"+sk]
	return cloneItem(it), ok
}

// Len returns the number of stored items.
func (d *DynamoDB) Len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.items)
}

func (d *DynamoDB) checkTable(name *string) error {
	if aws.ToString(name) != d.table {
		return &types.ResourceNotFoundException{Message: aws.String("Requested resource not found")}
	}
	return nil
}

func keyStrings(it attrs) (pk, sk string, err error) {
	p, ok1 := it["PK"].(*types.AttributeValueMemberS)
	s, ok2 := it["SK"].(*types.AttributeValueMemberS)
	if !ok1 || !ok2 {
		return "", "", validation("the item must carry string key attributes PK and SK")
	}
	return p.Value, s.Value, nil
}

func keyOf(it attrs) (string, error) {
	pk, sk, err := keyStrings(it)
	return pk + "\x00" + sk, err
}

func keyAttrs(it attrs) attrs { return attrs{"PK": it["PK"], "SK": it["SK"]} }

// write is one conditional write, from a single call or a transaction member.
type write struct {
	kind    string // put, update, delete, check
	key     attrs  // update, delete, check
	item    attrs  // put
	update  string
	cond    string
	names   map[string]string
	values  attrs
	retOld  bool // ReturnValuesOnConditionCheckFailure = ALL_OLD
	table   *string
	retMode types.ReturnValue
}

type outcome struct {
	k       string
	old     attrs // item before the write, nil if absent
	next    attrs // item after the write, nil if deleted
	failed  bool
	changes bool
}

// run evaluates one write against the current state and returns what it would do.
// It never mutates the table. Caller holds d.mu.
func (d *DynamoDB) run(w write) (outcome, error) {
	if err := d.checkTable(w.table); err != nil {
		return outcome{}, err
	}
	if err := checkPlaceholders(w.names, w.values, w.cond, w.update); err != nil {
		return outcome{}, err
	}
	key := w.key
	if w.kind == "put" {
		key = w.item
	}
	k, err := keyOf(key)
	if err != nil {
		return outcome{}, err
	}
	old := d.items[k]
	// An update expression is validated even when the condition fails, as DynamoDB does.
	var next attrs
	var uerr error
	if w.kind == "update" {
		base := &exprEnv{names: w.names, values: w.values, item: old}
		if old == nil {
			base.item = keyAttrs(key)
		}
		next, uerr = applyUpdate(w.update, base)
		if uerr != nil && !errors.Is(uerr, errMissingSource) {
			return outcome{}, uerr
		}
	}
	env := &exprEnv{names: w.names, values: w.values, item: old}
	ok, err := evalCondition(w.cond, env)
	if err != nil {
		return outcome{}, err
	}
	out := outcome{k: k, old: old}
	if !ok {
		out.failed = true
		return out, nil
	}
	if uerr != nil {
		return outcome{}, uerr
	}
	switch w.kind {
	case "put":
		out.next, out.changes = cloneItem(w.item), true
	case "delete":
		out.changes = true
	case "update":
		if nk, err := keyOf(next); err != nil || nk != k {
			return outcome{}, validation("one or more parameter values were invalid: cannot update attribute PK or SK")
		}
		out.next, out.changes = next, true
	}
	return out, nil
}

func (d *DynamoDB) commit(o outcome) {
	if !o.changes {
		return
	}
	if o.next == nil {
		delete(d.items, o.k)
		return
	}
	d.items[o.k] = o.next
}

func (o outcome) condErr(w write) error {
	e := &types.ConditionalCheckFailedException{Message: aws.String("The conditional request failed")}
	if w.retOld {
		e.Item = cloneItem(o.old)
	}
	return e
}

func (d *DynamoDB) single(w write) (outcome, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	o, err := d.run(w)
	if err != nil {
		return o, err
	}
	if o.failed {
		return o, o.condErr(w)
	}
	d.commit(o)
	return o, nil
}

func allOld(r types.ReturnValuesOnConditionCheckFailure) bool {
	return r == types.ReturnValuesOnConditionCheckFailureAllOld
}

func unsupportedLegacy(op string, expected bool, extra map[string]bool) error {
	if expected {
		return validation("%s: legacy parameters (Expected, ConditionalOperator) are not supported by the fake; use ConditionExpression", op)
	}
	for name, set := range extra {
		if set {
			return validation("%s: parameter %s is not supported by the fake", op, name)
		}
	}
	return nil
}

func checkReturnValues(op string, rv types.ReturnValue, allowNew bool) error {
	switch rv {
	case "", types.ReturnValueNone, types.ReturnValueAllOld:
		return nil
	case types.ReturnValueAllNew:
		if allowNew {
			return nil
		}
	}
	return validation("%s: ReturnValues %s is not supported by the fake", op, rv)
}

// PutItem implements awsapi.DynamoDB.
func (d *DynamoDB) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if err := unsupportedLegacy("PutItem", in.Expected != nil || in.ConditionalOperator != "", nil); err != nil {
		return nil, err
	}
	if err := checkReturnValues("PutItem", in.ReturnValues, false); err != nil {
		return nil, err
	}
	o, err := d.single(write{
		kind: "put", table: in.TableName, item: in.Item, cond: aws.ToString(in.ConditionExpression),
		names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, retOld: allOld(in.ReturnValuesOnConditionCheckFailure),
	})
	if err != nil {
		return nil, err
	}
	out := &dynamodb.PutItemOutput{}
	if in.ReturnValues == types.ReturnValueAllOld {
		out.Attributes = cloneItem(o.old)
	}
	return out, nil
}

// DeleteItem implements awsapi.DynamoDB.
func (d *DynamoDB) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if err := unsupportedLegacy("DeleteItem", in.Expected != nil || in.ConditionalOperator != "", nil); err != nil {
		return nil, err
	}
	if err := checkReturnValues("DeleteItem", in.ReturnValues, false); err != nil {
		return nil, err
	}
	o, err := d.single(write{
		kind: "delete", table: in.TableName, key: in.Key, cond: aws.ToString(in.ConditionExpression),
		names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, retOld: allOld(in.ReturnValuesOnConditionCheckFailure),
	})
	if err != nil {
		return nil, err
	}
	out := &dynamodb.DeleteItemOutput{}
	if in.ReturnValues == types.ReturnValueAllOld {
		out.Attributes = cloneItem(o.old)
	}
	return out, nil
}

// UpdateItem implements awsapi.DynamoDB. Missing items are created (upsert).
func (d *DynamoDB) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if err := unsupportedLegacy("UpdateItem", in.Expected != nil || in.ConditionalOperator != "", map[string]bool{"AttributeUpdates": in.AttributeUpdates != nil}); err != nil {
		return nil, err
	}
	if err := checkReturnValues("UpdateItem", in.ReturnValues, true); err != nil {
		return nil, err
	}
	o, err := d.single(write{
		kind: "update", table: in.TableName, key: in.Key, update: aws.ToString(in.UpdateExpression), cond: aws.ToString(in.ConditionExpression),
		names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, retOld: allOld(in.ReturnValuesOnConditionCheckFailure),
	})
	if err != nil {
		return nil, err
	}
	out := &dynamodb.UpdateItemOutput{}
	switch in.ReturnValues {
	case types.ReturnValueAllOld:
		out.Attributes = cloneItem(o.old)
	case types.ReturnValueAllNew:
		out.Attributes = cloneItem(o.next)
	}
	return out, nil
}

// GetItem implements awsapi.DynamoDB. Reads are always strongly consistent.
func (d *DynamoDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if err := d.checkTable(in.TableName); err != nil {
		return nil, err
	}
	if err := unsupportedLegacy("GetItem", false, map[string]bool{"AttributesToGet": in.AttributesToGet != nil}); err != nil {
		return nil, err
	}
	if err := checkPlaceholders(in.ExpressionAttributeNames, nil, aws.ToString(in.ProjectionExpression)); err != nil {
		return nil, err
	}
	if _, err := project(attrs{}, aws.ToString(in.ProjectionExpression), in.ExpressionAttributeNames); err != nil {
		return nil, err
	}
	k, err := keyOf(in.Key)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	it := d.items[k]
	if it == nil {
		return &dynamodb.GetItemOutput{}, nil
	}
	proj, err := project(it, aws.ToString(in.ProjectionExpression), in.ExpressionAttributeNames)
	return &dynamodb.GetItemOutput{Item: proj}, err
}

func project(it attrs, expr string, names map[string]string) (attrs, error) {
	if strings.TrimSpace(expr) == "" {
		return cloneItem(it), nil
	}
	out := attrs{}
	for _, part := range strings.Split(expr, ",") {
		name := strings.TrimSpace(part)
		switch {
		case strings.HasPrefix(name, "#"):
			resolved, ok := names[name]
			if !ok {
				return nil, validation("expression attribute name %s is not defined", name)
			}
			name = resolved
		case strings.ContainsAny(name, ".["):
			return nil, validation("nested ProjectionExpression paths are not supported by the fake: %s", name)
		case isReserved(name):
			return nil, validation("invalid ProjectionExpression: attribute name is a reserved keyword; reserved keyword: %s", name)
		}
		if strings.ContainsAny(name, ".[") {
			return nil, validation("nested ProjectionExpression paths are not supported by the fake: %s", name)
		}
		if v, ok := it[name]; ok {
			out[name] = cloneValue(v)
		}
	}
	return out, nil
}

// Query implements awsapi.DynamoDB.
func (d *DynamoDB) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if err := d.checkTable(in.TableName); err != nil {
		return nil, err
	}
	if in.IndexName != nil {
		return nil, validation("the fake has no secondary indexes")
	}
	if err := unsupportedLegacy("Query", in.ConditionalOperator != "", map[string]bool{"AttributesToGet": in.AttributesToGet != nil, "KeyConditions": in.KeyConditions != nil, "QueryFilter": in.QueryFilter != nil}); err != nil {
		return nil, err
	}
	if in.Limit != nil && *in.Limit <= 0 {
		return nil, validation("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value greater than or equal to 1", *in.Limit)
	}
	keyCond := aws.ToString(in.KeyConditionExpression)
	filter := aws.ToString(in.FilterExpression)
	if err := checkKeyCondition(keyCond, in.ExpressionAttributeNames); err != nil {
		return nil, err
	}
	if refersToKey(filter, in.ExpressionAttributeNames) {
		return nil, validation("filter expressions cannot contain key attributes (PK, SK)")
	}
	if err := checkPlaceholders(in.ExpressionAttributeNames, in.ExpressionAttributeValues, keyCond, filter, aws.ToString(in.ProjectionExpression)); err != nil {
		return nil, err
	}
	// Parse everything against an empty item before touching the table, so an
	// empty result set still reports invalid expressions.
	dry := &exprEnv{names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, item: attrs{}}
	for _, e := range []string{keyCond, filter} {
		if _, err := evalCondition(e, dry); err != nil {
			return nil, err
		}
	}
	if _, err := project(attrs{}, aws.ToString(in.ProjectionExpression), in.ExpressionAttributeNames); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	var matched []attrs
	for _, it := range d.items {
		ok, err := evalCondition(aws.ToString(in.KeyConditionExpression), &exprEnv{names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, item: it})
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, it)
		}
	}
	forward := in.ScanIndexForward == nil || *in.ScanIndexForward
	sort.Slice(matched, func(i, j int) bool {
		ki, _ := keyOf(matched[i])
		kj, _ := keyOf(matched[j])
		return (ki < kj) == forward
	})

	if in.ExclusiveStartKey != nil {
		sk, err := keyOf(in.ExclusiveStartKey)
		if err != nil {
			return nil, err
		}
		i := sort.Search(len(matched), func(i int) bool {
			k, _ := keyOf(matched[i])
			return (k > sk) == forward && k != sk
		})
		matched = matched[i:]
	}

	out := &dynamodb.QueryOutput{}
	evaluated := 0
	for i, it := range matched {
		if in.Limit != nil && evaluated >= int(*in.Limit) {
			out.LastEvaluatedKey = keyAttrs(cloneItem(matched[i-1]))
			break
		}
		evaluated++
		out.ScannedCount++
		ok, err := evalCondition(aws.ToString(in.FilterExpression), &exprEnv{names: in.ExpressionAttributeNames, values: in.ExpressionAttributeValues, item: it})
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		out.Count++
		if in.Select == types.SelectCount {
			continue
		}
		proj, err := project(it, aws.ToString(in.ProjectionExpression), in.ExpressionAttributeNames)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, proj)
	}
	return out, nil
}

// TransactWriteItems implements awsapi.DynamoDB: all members apply or none does.
func (d *DynamoDB) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	var writes []write
	for _, ti := range in.TransactItems {
		switch {
		case ti.Put != nil:
			p := ti.Put
			writes = append(writes, write{kind: "put", table: p.TableName, item: p.Item, cond: aws.ToString(p.ConditionExpression), names: p.ExpressionAttributeNames, values: p.ExpressionAttributeValues, retOld: allOld(p.ReturnValuesOnConditionCheckFailure)})
		case ti.Update != nil:
			u := ti.Update
			writes = append(writes, write{kind: "update", table: u.TableName, key: u.Key, update: aws.ToString(u.UpdateExpression), cond: aws.ToString(u.ConditionExpression), names: u.ExpressionAttributeNames, values: u.ExpressionAttributeValues, retOld: allOld(u.ReturnValuesOnConditionCheckFailure)})
		case ti.Delete != nil:
			x := ti.Delete
			writes = append(writes, write{kind: "delete", table: x.TableName, key: x.Key, cond: aws.ToString(x.ConditionExpression), names: x.ExpressionAttributeNames, values: x.ExpressionAttributeValues, retOld: allOld(x.ReturnValuesOnConditionCheckFailure)})
		case ti.ConditionCheck != nil:
			c := ti.ConditionCheck
			writes = append(writes, write{kind: "check", table: c.TableName, key: c.Key, cond: aws.ToString(c.ConditionExpression), names: c.ExpressionAttributeNames, values: c.ExpressionAttributeValues, retOld: allOld(c.ReturnValuesOnConditionCheckFailure)})
		default:
			return nil, validation("transaction member has no operation")
		}
	}
	if len(writes) == 0 || len(writes) > 100 {
		return nil, validation("a transaction needs between 1 and 100 items")
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	tok := aws.ToString(in.ClientRequestToken)
	fp := fingerprint(writes)
	now := d.Now()
	if prev, ok := d.tokens[tok]; ok && tok != "" {
		if now.Sub(prev.at) >= tokenTTL {
			delete(d.tokens, tok) // expired: the token is new again
		} else if prev.fingerprint != fp {
			return nil, &types.IdempotentParameterMismatchException{Message: aws.String("The request uses the same client token as a previous, but different, request")}
		} else {
			return &dynamodb.TransactWriteItemsOutput{}, nil
		}
	}

	outcomes := make([]outcome, len(writes))
	seen := map[string]bool{}
	anyFailed := false
	for i, w := range writes {
		o, err := d.run(w)
		if err != nil {
			return nil, err
		}
		if seen[o.k] {
			return nil, validation("transaction request cannot include multiple operations on one item")
		}
		seen[o.k] = true
		outcomes[i] = o
		anyFailed = anyFailed || o.failed
	}
	if anyFailed {
		reasons := make([]types.CancellationReason, len(writes))
		for i, o := range outcomes {
			code := "None"
			if o.failed {
				code = "ConditionalCheckFailed"
			}
			reasons[i] = types.CancellationReason{Code: aws.String(code)}
			if o.failed {
				reasons[i].Message = aws.String("The conditional request failed")
				if writes[i].retOld {
					reasons[i].Item = cloneItem(o.old)
				}
			}
		}
		return nil, &types.TransactionCanceledException{
			Message:             aws.String("Transaction cancelled, please refer cancellation reasons for specific reasons"),
			CancellationReasons: reasons,
		}
	}
	for _, o := range outcomes {
		d.commit(o)
	}
	if tok != "" {
		d.tokens[tok] = token{fingerprint: fp, at: now}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func fingerprint(ws []write) string {
	parts := make([]string, len(ws))
	for i, w := range ws {
		parts[i] = fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%s|%t", w.kind, aws.ToString(w.table), canonItem(w.key), canonItem(w.item),
			w.update, w.cond, canonNames(w.names), canonItem(w.values), w.retOld)
	}
	return strings.Join(parts, ";")
}
