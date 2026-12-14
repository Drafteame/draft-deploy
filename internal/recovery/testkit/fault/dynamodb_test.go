package fault

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const tbl = "state"

func s(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
func n(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }

func item(pk, sk string, kv ...string) map[string]types.AttributeValue {
	m := map[string]types.AttributeValue{"PK": s(pk), "SK": s(sk)}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = s(kv[i+1])
	}
	return m
}

func key(pk, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"PK": s(pk), "SK": s(sk)}
}

func mustPut(t *testing.T, d *DynamoDB, it map[string]types.AttributeValue) {
	t.Helper()
	if _, err := d.PutItem(t.Context(), &dynamodb.PutItemInput{TableName: aws.String(tbl), Item: it}); err != nil {
		t.Fatalf("put: %v", err)
	}
}

func TestPutIfNotExistsReturnsOldItemOnFailure(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	mustPut(t, d, item("p", "STATE", "owner", "a"))

	_, err := d.PutItem(t.Context(), &dynamodb.PutItemInput{
		TableName:                           aws.String(tbl),
		Item:                                item("p", "STATE", "owner", "b"),
		ConditionExpression:                 aws.String("attribute_not_exists(PK)"),
		ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
	})
	var cc *types.ConditionalCheckFailedException
	if !errors.As(err, &cc) {
		t.Fatalf("err = %v, want ConditionalCheckFailedException", err)
	}
	if got := cc.Item["owner"].(*types.AttributeValueMemberS).Value; got != "a" {
		t.Fatalf("returned owner = %q, want a", got)
	}
}

func TestPutConditionFailureWithoutReturnValuesHasNoItem(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	mustPut(t, d, item("p", "STATE"))
	_, err := d.PutItem(t.Context(), &dynamodb.PutItemInput{
		TableName: aws.String(tbl), Item: item("p", "STATE"),
		ConditionExpression: aws.String("attribute_not_exists(PK)"),
	})
	var cc *types.ConditionalCheckFailedException
	if !errors.As(err, &cc) || cc.Item != nil {
		t.Fatalf("err = %v item=%v, want ConditionalCheckFailedException without item", err, cc)
	}
}

func TestUpdateWithRevisionConditionAndCounter(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	it := item("p", "OP#1", "status", "RUNNING")
	it["revision"] = n("1")
	mustPut(t, d, it)

	upd := func(rev string) (*dynamodb.UpdateItemOutput, error) {
		return d.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
			TableName:                 aws.String(tbl),
			Key:                       key("p", "OP#1"),
			UpdateExpression:          aws.String("SET #s = :s, revision = revision + :one"),
			ConditionExpression:       aws.String("revision = :r"),
			ExpressionAttributeNames:  map[string]string{"#s": "status"},
			ExpressionAttributeValues: map[string]types.AttributeValue{":s": s("BLOCKED"), ":one": n("1"), ":r": n(rev)},
			ReturnValues:              types.ReturnValueAllNew,
		})
	}
	out, err := upd("1")
	if err != nil {
		t.Fatalf("first update: %v", err)
	}
	if got := out.Attributes["revision"].(*types.AttributeValueMemberN).Value; got != "2" {
		t.Fatalf("revision = %s, want 2", got)
	}
	var cc *types.ConditionalCheckFailedException
	if _, err := upd("1"); !errors.As(err, &cc) {
		t.Fatalf("stale update err = %v, want ConditionalCheckFailedException", err)
	}
}

func TestUpdateIfNotExistsRemoveAndAdd(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	it := item("p", "STATE", "gone", "x")
	it["epoch"] = n("3")
	mustPut(t, d, it)
	out, err := d.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
		TableName:                 aws.String(tbl),
		Key:                       key("p", "STATE"),
		UpdateExpression:          aws.String("SET #o = if_not_exists(#o, :o) REMOVE gone ADD epoch :one"),
		ExpressionAttributeNames:  map[string]string{"#o": "owner"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":o": s("exec-1"), ":one": n("1")},
		ReturnValues:              types.ReturnValueAllNew,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, ok := out.Attributes["gone"]; ok {
		t.Fatal("gone should be removed")
	}
	if out.Attributes["owner"].(*types.AttributeValueMemberS).Value != "exec-1" || out.Attributes["epoch"].(*types.AttributeValueMemberN).Value != "4" {
		t.Fatalf("attributes = %v", out.Attributes)
	}
}

func TestDeleteConditionAndGet(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	mustPut(t, d, item("p", "a", "owner", "x"))
	_, err := d.DeleteItem(t.Context(), &dynamodb.DeleteItemInput{
		TableName: aws.String(tbl), Key: key("p", "a"),
		ConditionExpression:       aws.String("#o = :o"),
		ExpressionAttributeNames:  map[string]string{"#o": "owner"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":o": s("y")},
	})
	var cc *types.ConditionalCheckFailedException
	if !errors.As(err, &cc) {
		t.Fatalf("err = %v, want condition failure", err)
	}
	if _, err := d.DeleteItem(t.Context(), &dynamodb.DeleteItemInput{TableName: aws.String(tbl), Key: key("p", "a")}); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "a"), ConsistentRead: aws.Bool(true)})
	if err != nil || got.Item != nil {
		t.Fatalf("get after delete = %v, %v", got, err)
	}
}

func TestTransactWriteIsAllOrNothing(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	mustPut(t, d, item("p", "STATE", "owner", "a"))

	_, err := d.TransactWriteItems(t.Context(), &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: aws.String(tbl), Item: item("p", "OP#1")}},
		{Put: &types.Put{
			TableName: aws.String(tbl), Item: item("p", "STATE", "owner", "b"),
			ConditionExpression:                 aws.String("#o = :o"),
			ExpressionAttributeNames:            map[string]string{"#o": "owner"},
			ExpressionAttributeValues:           map[string]types.AttributeValue{":o": s("zzz")},
			ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
		}},
	}})
	var tc *types.TransactionCanceledException
	if !errors.As(err, &tc) || len(tc.CancellationReasons) != 2 {
		t.Fatalf("err = %v, want TransactionCanceledException with 2 reasons", err)
	}
	if *tc.CancellationReasons[0].Code != "None" || *tc.CancellationReasons[1].Code != "ConditionalCheckFailed" {
		t.Fatalf("codes = %v %v", *tc.CancellationReasons[0].Code, *tc.CancellationReasons[1].Code)
	}
	if tc.CancellationReasons[1].Item["owner"].(*types.AttributeValueMemberS).Value != "a" {
		t.Fatal("failed reason should carry the old item")
	}
	if got, _ := d.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "OP#1")}); got.Item != nil {
		t.Fatal("first write of a cancelled transaction must not be applied")
	}

	_, err = d.TransactWriteItems(t.Context(), &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: aws.String(tbl), Item: item("p", "OP#1")}},
		{Update: &types.Update{
			TableName: aws.String(tbl), Key: key("p", "STATE"),
			UpdateExpression:          aws.String("SET #o = :n"),
			ConditionExpression:       aws.String("#o = :o"),
			ExpressionAttributeNames:  map[string]string{"#o": "owner"},
			ExpressionAttributeValues: map[string]types.AttributeValue{":o": s("a"), ":n": s("b")},
		}},
		{ConditionCheck: &types.ConditionCheck{
			TableName: aws.String(tbl), Key: key("p", "STATE"),
			ConditionExpression: aws.String("attribute_exists(PK)"),
		}},
	}})
	// Two operations on the same item are rejected by DynamoDB.
	if err == nil {
		t.Fatal("two operations on one item must be rejected")
	}
	_, err = d.TransactWriteItems(t.Context(), &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: aws.String(tbl), Item: item("p", "OP#1")}},
		{Update: &types.Update{
			TableName: aws.String(tbl), Key: key("p", "STATE"),
			UpdateExpression:          aws.String("SET #o = :n"),
			ConditionExpression:       aws.String("#o = :o"),
			ExpressionAttributeNames:  map[string]string{"#o": "owner"},
			ExpressionAttributeValues: map[string]types.AttributeValue{":o": s("a"), ":n": s("b")},
		}},
	}})
	if err != nil {
		t.Fatalf("transaction: %v", err)
	}
}

func TestTransactClientRequestTokenIsIdempotent(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	in := &dynamodb.TransactWriteItemsInput{
		ClientRequestToken: aws.String("tok"),
		TransactItems: []types.TransactWriteItem{{Put: &types.Put{
			TableName: aws.String(tbl), Item: item("p", "OP#1"),
			ConditionExpression: aws.String("attribute_not_exists(PK)"),
		}}},
	}
	for i := range 2 {
		if _, err := d.TransactWriteItems(t.Context(), in); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
}

func TestQueryOrderPrefixPaginationAndFilter(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	for _, sk := range []string{"OP#1#STEP#000000000002", "OP#1#STEP#000000000001", "OP#1#STEP#000000000003", "OP#1", "OP#2#STEP#000000000001"} {
		mustPut(t, d, item("p", sk, "kind", "X"))
	}
	mustPut(t, d, item("other", "OP#1#STEP#000000000001"))

	q := func(fwd bool, limit int32, start map[string]types.AttributeValue) *dynamodb.QueryOutput {
		out, err := d.Query(t.Context(), &dynamodb.QueryInput{
			TableName:                 aws.String(tbl),
			KeyConditionExpression:    aws.String("PK = :pk AND begins_with(SK, :p)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":pk": s("p"), ":p": s("OP#1#STEP#")},
			ScanIndexForward:          aws.Bool(fwd),
			Limit:                     aws.Int32(limit),
			ExclusiveStartKey:         start,
			ConsistentRead:            aws.Bool(true),
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := q(true, 2, nil)
	if len(first.Items) != 2 || first.LastEvaluatedKey == nil {
		t.Fatalf("first page = %d items, lek=%v", len(first.Items), first.LastEvaluatedKey)
	}
	if got := first.Items[0]["SK"].(*types.AttributeValueMemberS).Value; got != "OP#1#STEP#000000000001" {
		t.Fatalf("first SK = %s", got)
	}
	second := q(true, 2, first.LastEvaluatedKey)
	if len(second.Items) != 1 || second.LastEvaluatedKey != nil {
		t.Fatalf("second page = %d items, lek=%v", len(second.Items), second.LastEvaluatedKey)
	}
	rev := q(false, 10, nil)
	if got := rev.Items[0]["SK"].(*types.AttributeValueMemberS).Value; got != "OP#1#STEP#000000000003" || len(rev.Items) != 3 {
		t.Fatalf("reverse first SK = %s (%d items)", got, len(rev.Items))
	}

	f, err := d.Query(t.Context(), &dynamodb.QueryInput{
		TableName:                 aws.String(tbl),
		KeyConditionExpression:    aws.String("PK = :pk"),
		FilterExpression:          aws.String("kind = :sk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": s("p"), ":sk": s("Y")},
	})
	if err != nil || len(f.Items) != 0 {
		t.Fatalf("filter = %v, %v", f, err)
	}
}

func TestUnsupportedAndInvalidInputsAreRejected(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	if _, err := d.PutItem(t.Context(), &dynamodb.PutItemInput{TableName: aws.String("other"), Item: item("p", "a")}); err == nil {
		t.Fatal("unknown table must fail")
	}
	if _, err := d.PutItem(t.Context(), &dynamodb.PutItemInput{TableName: aws.String(tbl), Item: map[string]types.AttributeValue{"PK": s("p")}}); err == nil {
		t.Fatal("nothing SK must fail")
	}
	if _, err := d.PutItem(t.Context(), &dynamodb.PutItemInput{
		TableName: aws.String(tbl), Item: item("p", "a"), ConditionExpression: aws.String("attribute_type(x, :t)"),
	}); err == nil {
		t.Fatal("unsupported function must fail, not pass silently")
	}
	if _, err := d.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
		TableName: aws.String(tbl), Key: key("p", "a"), UpdateExpression: aws.String("SET PK = :v"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":v": s("x")},
	}); err == nil {
		t.Fatal("changing a key attribute must fail")
	}
}

func TestConditionOperators(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	it := item("p", "STATE", "owner", "a")
	it["exp"] = n("100")
	mustPut(t, d, it)
	all := map[string]types.AttributeValue{":now": n("50"), ":late": n("150"), ":a": s("a"), ":b": s("b"), ":one": n("1")}
	cases := map[string]bool{
		"exp > :now AND #o = :a":                     true,
		"exp < :now OR #o = :b":                      false,
		"NOT (#o = :b)":                              true,
		"exp BETWEEN :now AND :late":                 true,
		"#o IN (:a, :b)":                             true,
		"#o <> :a":                                   false,
		"nothing <> :a":                              true,
		"attribute_exists(#o) AND size(#o) = :one":   true,
		"contains(#o, :a)":                           true,
		"attribute_not_exists(nothing)":              true,
		"(exp >= :now AND exp <= :late) AND #o = :a": true,
	}
	for expr, want := range cases {
		_, err := d.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
			TableName: aws.String(tbl), Key: key("p", "STATE"),
			UpdateExpression:          aws.String("SET touched = :one"),
			ConditionExpression:       aws.String(expr),
			ExpressionAttributeNames:  usedNames(expr),
			ExpressionAttributeValues: usedValues(expr, all),
		})
		var cc *types.ConditionalCheckFailedException
		switch {
		case want && err != nil:
			t.Errorf("%q: want pass, got %v", expr, err)
		case !want && !errors.As(err, &cc):
			t.Errorf("%q: want condition failure, got %v", expr, err)
		}
	}
}

func usedNames(expr string) map[string]string {
	if strings.Contains(expr, "#o") {
		return map[string]string{"#o": "owner"}
	}
	return nil
}

// usedValues keeps ":one" (used by the update expression) and the placeholders
// the condition mentions.
func usedValues(expr string, all map[string]types.AttributeValue) map[string]types.AttributeValue {
	out := map[string]types.AttributeValue{":one": all[":one"]}
	for k, v := range all {
		if strings.Contains(expr, k+")") || strings.Contains(expr, k+" ") || strings.HasSuffix(expr, k) || strings.Contains(expr, k+",") {
			out[k] = v
		}
	}
	return out
}
