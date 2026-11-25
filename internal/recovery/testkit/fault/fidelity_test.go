package fault

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
)

func wantValidation(t *testing.T, err error, contains string) {
	t.Helper()
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "ValidationException" {
		t.Fatalf("err = %v, want ValidationException", err)
	}
	if !strings.Contains(err.Error(), contains) {
		t.Fatalf("err = %v, want it to mention %q", err, contains)
	}
}

func seeded(t *testing.T) *DynamoDB {
	t.Helper()
	d := NewDynamoDB(tbl)
	it := item("p", "STATE", "status", "RUNNING")
	it["revision"] = n("1")
	mustPut(t, d, it)
	return d
}

func TestReservedWordsMustBeAliased(t *testing.T) {
	t.Parallel()
	d := seeded(t)
	for _, name := range []string{"status", "name", "size", "owner", "Status"} {
		_, err := d.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
			TableName: aws.String(tbl), Key: key("p", "STATE"),
			UpdateExpression:          aws.String("SET " + name + " = :v"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")},
		})
		wantValidation(t, err, "reserved keyword")
	}
	// Not reserved, and aliased reserved words, work.
	_, err := d.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
		TableName: aws.String(tbl), Key: key("p", "STATE"),
		UpdateExpression:          aws.String("SET revision = revision + :one, #s = :v"),
		ExpressionAttributeNames:  map[string]string{"#s": "status"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":one": n("1"), ":v": s("BLOCKED")},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Reserved in a condition and in a projection too, even if the condition would fail.
	_, err = d.PutItem(t.Context(), &dynamodb.PutItemInput{
		TableName: aws.String(tbl), Item: item("p", "x"), ConditionExpression: aws.String("status = :v"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")},
	})
	wantValidation(t, err, "reserved keyword")
	_, err = d.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "STATE"), ProjectionExpression: aws.String("status")})
	wantValidation(t, err, "reserved keyword")
}

func TestReservedWordInUpdateIsRejectedEvenWhenConditionFails(t *testing.T) {
	t.Parallel()
	d := seeded(t)
	_, err := d.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
		TableName: aws.String(tbl), Key: key("p", "STATE"),
		UpdateExpression:          aws.String("SET name = :v"),
		ConditionExpression:       aws.String("attribute_not_exists(PK)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")},
	})
	wantValidation(t, err, "reserved keyword")
}

func TestUnusedPlaceholdersAreRejected(t *testing.T) {
	t.Parallel()
	d := seeded(t)
	_, err := d.PutItem(t.Context(), &dynamodb.PutItemInput{
		TableName: aws.String(tbl), Item: item("p", "a"), ConditionExpression: aws.String("attribute_not_exists(PK)"),
		ExpressionAttributeNames: map[string]string{"#x": "x"},
	})
	wantValidation(t, err, "unused")
	_, err = d.PutItem(t.Context(), &dynamodb.PutItemInput{
		TableName: aws.String(tbl), Item: item("p", "a"), ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")},
	})
	wantValidation(t, err, "unused")
	_, err = d.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "STATE"), ExpressionAttributeNames: map[string]string{"#x": "x"}})
	wantValidation(t, err, "unused")
	_, err = d.Query(t.Context(), &dynamodb.QueryInput{
		TableName: aws.String(tbl), KeyConditionExpression: aws.String("PK = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": s("p"), ":extra": s("x")},
	})
	wantValidation(t, err, "unused")
	// A value used only by one member of a transaction is judged per member.
	_, err = d.TransactWriteItems(t.Context(), &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: aws.String(tbl), Item: item("p", "b"), ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")}}},
	}})
	wantValidation(t, err, "unused")
	// Undefined placeholders are rejected too.
	_, err = d.PutItem(t.Context(), &dynamodb.PutItemInput{TableName: aws.String(tbl), Item: item("p", "a"), ConditionExpression: aws.String("#x = :v")})
	wantValidation(t, err, "not defined")
}

func TestUnsupportedFeaturesAreRejectedNotIgnored(t *testing.T) {
	t.Parallel()
	d := seeded(t)
	ctx := t.Context()
	tn := aws.String(tbl)
	legacy := map[string]types.ExpectedAttributeValue{"a": {Exists: aws.Bool(false)}}
	cases := map[string]func() error{
		"put Expected": func() error {
			_, err := d.PutItem(ctx, &dynamodb.PutItemInput{TableName: tn, Item: item("p", "a"), Expected: legacy})
			return err
		},
		"put ConditionalOperator": func() error {
			_, err := d.PutItem(ctx, &dynamodb.PutItemInput{TableName: tn, Item: item("p", "a"), ConditionalOperator: types.ConditionalOperatorAnd})
			return err
		},
		"put ALL_NEW": func() error {
			_, err := d.PutItem(ctx, &dynamodb.PutItemInput{TableName: tn, Item: item("p", "a"), ReturnValues: types.ReturnValueAllNew})
			return err
		},
		"delete ALL_NEW": func() error {
			_, err := d.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: tn, Key: key("p", "a"), ReturnValues: types.ReturnValueAllNew})
			return err
		},
		"delete Expected": func() error {
			_, err := d.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: tn, Key: key("p", "a"), Expected: legacy})
			return err
		},
		"update UPDATED_NEW": func() error {
			_, err := d.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: tn, Key: key("p", "STATE"), UpdateExpression: aws.String("SET a = :v"), ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")}, ReturnValues: types.ReturnValueUpdatedNew})
			return err
		},
		"update AttributeUpdates": func() error {
			_, err := d.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: tn, Key: key("p", "STATE"), AttributeUpdates: map[string]types.AttributeValueUpdate{"a": {Value: s("x")}}})
			return err
		},
		"update Expected": func() error {
			_, err := d.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: tn, Key: key("p", "STATE"), UpdateExpression: aws.String("REMOVE a"), Expected: legacy})
			return err
		},
		"get AttributesToGet": func() error {
			_, err := d.GetItem(ctx, &dynamodb.GetItemInput{TableName: tn, Key: key("p", "STATE"), AttributesToGet: []string{"a"}})
			return err
		},
		"get nested projection": func() error {
			_, err := d.GetItem(ctx, &dynamodb.GetItemInput{TableName: tn, Key: key("p", "STATE"), ProjectionExpression: aws.String("a.b")})
			return err
		},
		"query KeyConditions": func() error {
			_, err := d.Query(ctx, &dynamodb.QueryInput{TableName: tn, KeyConditions: map[string]types.Condition{"PK": {ComparisonOperator: types.ComparisonOperatorEq, AttributeValueList: []types.AttributeValue{s("p")}}}})
			return err
		},
		"query QueryFilter": func() error {
			_, err := d.Query(ctx, &dynamodb.QueryInput{TableName: tn, KeyConditionExpression: aws.String("PK = :p"), ExpressionAttributeValues: map[string]types.AttributeValue{":p": s("p")}, QueryFilter: map[string]types.Condition{"a": {ComparisonOperator: types.ComparisonOperatorNull}}})
			return err
		},
		"query AttributesToGet": func() error {
			_, err := d.Query(ctx, &dynamodb.QueryInput{TableName: tn, KeyConditionExpression: aws.String("PK = :p"), ExpressionAttributeValues: map[string]types.AttributeValue{":p": s("p")}, AttributesToGet: []string{"a"}})
			return err
		},
		"query nested projection": func() error {
			_, err := d.Query(ctx, &dynamodb.QueryInput{TableName: tn, KeyConditionExpression: aws.String("PK = :p"), ExpressionAttributeValues: map[string]types.AttributeValue{":p": s("p")}, ProjectionExpression: aws.String("a.b")})
			return err
		},
		"overlapping SET paths": func() error {
			_, err := d.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: tn, Key: key("p", "STATE"), UpdateExpression: aws.String("SET a = :v, a.b = :v"), ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")}})
			return err
		},
		"same path SET and REMOVE": func() error {
			_, err := d.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: tn, Key: key("p", "STATE"), UpdateExpression: aws.String("SET a = :v REMOVE a"), ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")}})
			return err
		},
		"DELETE clause": func() error {
			_, err := d.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: tn, Key: key("p", "STATE"), UpdateExpression: aws.String("DELETE a :v"), ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")}})
			return err
		},
	}
	for name, fn := range cases {
		wantValidation(t, fn(), "")
		_ = name
	}
}

func TestContainsOnSets(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	it := item("p", "STATE")
	it["ss"] = &types.AttributeValueMemberSS{Value: []string{"a", "b"}}
	it["ns"] = &types.AttributeValueMemberNS{Value: []string{"1", "2.50"}}
	it["bs"] = &types.AttributeValueMemberBS{Value: [][]byte{[]byte("x"), []byte("y")}}
	mustPut(t, d, it)
	check := func(expr string, vals map[string]types.AttributeValue, want bool) {
		t.Helper()
		_, err := d.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
			TableName: aws.String(tbl), Key: key("p", "STATE"), UpdateExpression: aws.String("REMOVE zz"),
			ConditionExpression: aws.String(expr), ExpressionAttributeValues: vals,
		})
		var cc *types.ConditionalCheckFailedException
		if want && err != nil || !want && !errors.As(err, &cc) {
			t.Errorf("%s: want=%v err=%v", expr, want, err)
		}
	}
	check("contains(ss, :v)", map[string]types.AttributeValue{":v": s("b")}, true)
	check("contains(ss, :v)", map[string]types.AttributeValue{":v": s("z")}, false)
	check("contains(ns, :v)", map[string]types.AttributeValue{":v": n("2.5")}, true)
	check("contains(bs, :v)", map[string]types.AttributeValue{":v": &types.AttributeValueMemberB{Value: []byte("y")}}, true)
	check("contains(bs, :v)", map[string]types.AttributeValue{":v": s("y")}, false)
}

func TestQueryValidation(t *testing.T) {
	t.Parallel()
	d := seeded(t)
	q := func(in *dynamodb.QueryInput) error {
		in.TableName = aws.String(tbl)
		_, err := d.Query(t.Context(), in)
		return err
	}
	pk := map[string]types.AttributeValue{":pk": s("p")}
	for _, limit := range []int32{0, -1} {
		wantValidation(t, q(&dynamodb.QueryInput{KeyConditionExpression: aws.String("PK = :pk"), ExpressionAttributeValues: pk, Limit: aws.Int32(limit)}), "limit")
	}
	wantValidation(t, q(&dynamodb.QueryInput{}), "KeyConditionExpression")
	wantValidation(t, q(&dynamodb.QueryInput{KeyConditionExpression: aws.String("begins_with(SK, :pk)"), ExpressionAttributeValues: pk}), "KeyConditionExpression")
	wantValidation(t, q(&dynamodb.QueryInput{KeyConditionExpression: aws.String("PK > :pk"), ExpressionAttributeValues: pk}), "KeyConditionExpression")
	wantValidation(t, q(&dynamodb.QueryInput{KeyConditionExpression: aws.String("PK = :pk OR SK = :pk"), ExpressionAttributeValues: pk}), "KeyConditionExpression")
	wantValidation(t, q(&dynamodb.QueryInput{KeyConditionExpression: aws.String("PK = :pk AND SK = :pk AND SK = :pk"), ExpressionAttributeValues: pk}), "KeyConditionExpression")
	wantValidation(t, q(&dynamodb.QueryInput{KeyConditionExpression: aws.String("PK = :pk"), FilterExpression: aws.String("SK = :pk"), ExpressionAttributeValues: pk}), "key attributes")
	// Valid shapes: SK clause first, aliased names, BETWEEN.
	for _, kc := range []string{"SK = :pk AND PK = :pk", "#k = :pk AND SK BETWEEN :a AND :z", ":pk = PK"} {
		in := &dynamodb.QueryInput{KeyConditionExpression: aws.String(kc), ExpressionAttributeValues: map[string]types.AttributeValue{":pk": s("p"), ":a": s("a"), ":z": s("z")}}
		if strings.Contains(kc, "#k") {
			in.ExpressionAttributeNames = map[string]string{"#k": "PK"}
		} else {
			delete(in.ExpressionAttributeValues, ":a")
			delete(in.ExpressionAttributeValues, ":z")
		}
		if err := q(in); err != nil {
			t.Errorf("%q: %v", kc, err)
		}
	}
}

func transactPut(tok string, sk string, extra string) *dynamodb.TransactWriteItemsInput {
	return &dynamodb.TransactWriteItemsInput{
		ClientRequestToken: aws.String(tok),
		TransactItems:      []types.TransactWriteItem{{Put: &types.Put{TableName: aws.String(tbl), Item: item("p", sk, "v", extra)}}},
	}
}

func TestClientRequestTokenMismatchAndExpiry(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	now := time.Unix(1_000_000, 0)
	d.Now = func() time.Time { return now }

	if _, err := d.TransactWriteItems(t.Context(), transactPut("tok", "a", "1")); err != nil {
		t.Fatal(err)
	}
	var mismatch *types.IdempotentParameterMismatchException
	if _, err := d.TransactWriteItems(t.Context(), transactPut("tok", "a", "2")); !errors.As(err, &mismatch) {
		t.Fatalf("err = %v, want IdempotentParameterMismatchException", err)
	}
	if _, err := d.TransactWriteItems(t.Context(), transactPut("tok", "a", "1")); err != nil {
		t.Fatalf("same request with same token: %v", err)
	}
	now = now.Add(tokenTTL)
	if _, err := d.TransactWriteItems(t.Context(), transactPut("tok", "a", "2")); err != nil {
		t.Fatalf("after the token expired it is new again: %v", err)
	}
	got, _ := d.Get("p", "a")
	if got["v"].(*types.AttributeValueMemberS).Value != "2" {
		t.Fatal("the request with the expired token should have applied")
	}
}

func TestSetsCompareWithoutOrderAndBetweenBounds(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	it := item("p", "STATE")
	it["ss"] = &types.AttributeValueMemberSS{Value: []string{"a", "b", "c"}}
	it["num"] = n("5")
	it["flag"] = &types.AttributeValueMemberBOOL{Value: true}
	mustPut(t, d, it)
	upd := func(cond string, vals map[string]types.AttributeValue) error {
		_, err := d.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
			TableName: aws.String(tbl), Key: key("p", "STATE"), UpdateExpression: aws.String("REMOVE zz"),
			ConditionExpression: aws.String(cond), ExpressionAttributeValues: vals,
		})
		return err
	}
	if err := upd("ss = :v", map[string]types.AttributeValue{":v": &types.AttributeValueMemberSS{Value: []string{"c", "a", "b", "a"}}}); err != nil {
		t.Fatalf("sets with another order must be equal: %v", err)
	}
	var cc *types.ConditionalCheckFailedException
	if err := upd("ss = :v", map[string]types.AttributeValue{":v": &types.AttributeValueMemberSS{Value: []string{"a", "b"}}}); !errors.As(err, &cc) {
		t.Fatalf("different sets: err = %v", err)
	}
	wantValidation(t, upd("num BETWEEN :hi AND :lo", map[string]types.AttributeValue{":lo": n("1"), ":hi": n("9")}), "BETWEEN")
	wantValidation(t, upd("size(num) = :one", map[string]types.AttributeValue{":one": n("1")}), "function")
	wantValidation(t, upd("size(flag) = :one", map[string]types.AttributeValue{":one": n("1")}), "function")
}

func TestStoredAndReturnedItemsAreCopies(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	bs := &types.AttributeValueMemberBS{Value: [][]byte{[]byte("abc")}}
	it := item("p", "a")
	it["bs"] = bs
	mustPut(t, d, it)
	bs.Value[0][0] = 'Z' // caller mutates its own input after the put
	out, err := d.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "a")})
	if err != nil {
		t.Fatal(err)
	}
	got := out.Item["bs"].(*types.AttributeValueMemberBS)
	if string(got.Value[0]) != "abc" {
		t.Fatalf("stored value changed through the caller's slice: %q", got.Value[0])
	}
	got.Value[0][0] = 'Q' // and through the returned item
	again, _ := d.Get("p", "a")
	if string(again["bs"].(*types.AttributeValueMemberBS).Value[0]) != "abc" {
		t.Fatal("stored value changed through a returned item")
	}
}

func TestConcurrentConditionalPutsHaveOneWinner(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	const workers = 64
	var wins, losses atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := d.PutItem(t.Context(), &dynamodb.PutItemInput{
				TableName: aws.String(tbl), Item: item("p", "STATE", "owner", string(rune('a'+i%26))),
				ConditionExpression: aws.String("attribute_not_exists(PK)"),
			})
			var cc *types.ConditionalCheckFailedException
			switch {
			case err == nil:
				wins.Add(1)
			case errors.As(err, &cc):
				losses.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 || losses.Load() != workers-1 {
		t.Fatalf("wins=%d losses=%d, want exactly one winner", wins.Load(), losses.Load())
	}
}

func TestTransactionRejectsDuplicateOperationsOnOneItem(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	pair := func(a, b types.TransactWriteItem) error {
		_, err := d.TransactWriteItems(t.Context(), &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{a, b}})
		return err
	}
	put := func(sk string) types.TransactWriteItem {
		return types.TransactWriteItem{Put: &types.Put{TableName: aws.String(tbl), Item: item("p", sk)}}
	}
	check := types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{TableName: aws.String(tbl), Key: key("p", "a"), ConditionExpression: aws.String("attribute_not_exists(PK)")}}
	del := types.TransactWriteItem{Delete: &types.Delete{TableName: aws.String(tbl), Key: key("p", "a")}}
	for name, err := range map[string]error{
		"put+put":      pair(put("a"), put("a")),
		"put+check":    pair(put("a"), check),
		"check+delete": pair(check, del),
	} {
		wantValidation(t, err, "multiple operations")
		_ = name
	}
	if d.Len() != 0 {
		t.Fatal("a rejected transaction must not apply anything")
	}
	if err := pair(put("a"), put("b")); err != nil {
		t.Fatalf("different items: %v", err)
	}
}

// DynamoDB validates expressions before it looks at any item, so an empty
// table must give the same ValidationException as a full one.
func TestExpressionsAreValidatedOnAnEmptyTable(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	pk := map[string]types.AttributeValue{":pk": s("p")}
	query := func(in *dynamodb.QueryInput) error {
		in.TableName = aws.String(tbl)
		if in.KeyConditionExpression == nil {
			in.KeyConditionExpression = aws.String("PK = :pk")
		}
		if in.ExpressionAttributeValues == nil {
			in.ExpressionAttributeValues = pk
		}
		_, err := d.Query(t.Context(), in)
		return err
	}
	withVals := func(extra string, v types.AttributeValue) map[string]types.AttributeValue {
		return map[string]types.AttributeValue{":pk": s("p"), extra: v}
	}
	wantValidation(t, query(&dynamodb.QueryInput{FilterExpression: aws.String("status = :p"), ExpressionAttributeValues: withVals(":p", s("x"))}), "reserved keyword")
	wantValidation(t, query(&dynamodb.QueryInput{ProjectionExpression: aws.String("status")}), "reserved keyword")
	wantValidation(t, query(&dynamodb.QueryInput{FilterExpression: aws.String("kind = = :p"), ExpressionAttributeValues: withVals(":p", s("x"))}), "")
	wantValidation(t, query(&dynamodb.QueryInput{FilterExpression: aws.String("kind BETWEEN :b AND :a"), ExpressionAttributeValues: map[string]types.AttributeValue{":pk": s("p"), ":a": n("1"), ":b": n("2")}}), "BETWEEN")
	wantValidation(t, query(&dynamodb.QueryInput{ExpressionAttributeNames: map[string]string{"#x": "x"}}), "unused")
	wantValidation(t, query(&dynamodb.QueryInput{KeyConditionExpression: aws.String("PK = :pk AND SK =")}), "KeyConditionExpression")
	wantValidation(t, query(&dynamodb.QueryInput{FilterExpression: aws.String("kind = :p AND"), ExpressionAttributeValues: withVals(":p", s("x"))}), "")

	_, err := d.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "nope"), ProjectionExpression: aws.String("status")})
	wantValidation(t, err, "reserved keyword")
	_, err = d.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "nope"), ProjectionExpression: aws.String("a.b")})
	wantValidation(t, err, "nested")
	_, err = d.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "nope"), ProjectionExpression: aws.String("#u"), ExpressionAttributeNames: map[string]string{"#u": "ok", "#v": "v"}})
	wantValidation(t, err, "unused")

	// Valid expressions still work on the empty table.
	if err := query(&dynamodb.QueryInput{FilterExpression: aws.String("#s = :p"), ProjectionExpression: aws.String("#s"), ExpressionAttributeNames: map[string]string{"#s": "status"}, ExpressionAttributeValues: withVals(":p", s("x"))}); err != nil {
		t.Fatal(err)
	}
}
