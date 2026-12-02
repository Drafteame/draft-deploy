package model

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Op.ReleaseSHA is additive (contract-14): set values round-trip, an empty one
// is not stored, and an OP written before it existed decodes with ReleaseSHA ""
// (resume then refuses it: there is no fallback).
func TestOpReleaseSHARoundTripOmitAndOldRow(t *testing.T) {
	t.Parallel()
	const sha = "0123456789abcdef0123456789abcdef01234567"
	in := Op{Kind: OpKindDeploy, Status: OpPending, Direction: DirectionForward, Revision: 1, ReleaseSHA: sha}
	av, err := attributevalue.MarshalMap(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := av["releaseSha"].(*types.AttributeValueMemberS).Value; got != sha {
		t.Fatalf("releaseSha = %q", got)
	}
	var back Op
	if err := attributevalue.UnmarshalMap(av, &back); err != nil || !reflect.DeepEqual(in, back) {
		t.Fatalf("round trip: %+v (%v)", back, err)
	}
	j, err := json.Marshal(in)
	if err != nil || !strings.Contains(string(j), `"releaseSha":"`+sha+`"`) {
		t.Fatalf("json = %s (%v)", j, err)
	}
	var jb Op
	if err := json.Unmarshal(j, &jb); err != nil || jb.ReleaseSHA != sha {
		t.Fatalf("json round trip: %+v (%v)", jb, err)
	}
	zero, err := attributevalue.MarshalMap(Op{Kind: OpKindDeploy, Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := zero["releaseSha"]; ok {
		t.Fatal("an empty releaseSha must be omitted")
	}
	j, err = json.Marshal(Op{})
	if err != nil || strings.Contains(string(j), "releaseSha") {
		t.Fatalf("json must omit an empty releaseSha: %s (%v)", j, err)
	}
	old := map[string]types.AttributeValue{
		"kind":     &types.AttributeValueMemberS{Value: "DEPLOY"},
		"status":   &types.AttributeValueMemberS{Value: "PENDING"},
		"revision": &types.AttributeValueMemberN{Value: "3"},
	}
	var o Op
	if err := attributevalue.UnmarshalMap(old, &o); err != nil || o.ReleaseSHA != "" || o.Revision != 3 || o.Kind != OpKindDeploy {
		t.Fatalf("old row: %+v (%v)", o, err)
	}
}

// The ledger never recorded the rollout strategy, but a row, step or JSON document that carries a strategy attribute
// ("canary", written by an older build or by a tool) still decodes: unknown attributes are ignored, so the retirement of the
// canary strategy cannot make an old operation unreadable (status, resume, rollback and revert read it as before).
func TestOpWithARetiredStrategyAttributeStillDecodes(t *testing.T) {
	t.Parallel()
	row := map[string]types.AttributeValue{
		"kind": &types.AttributeValueMemberS{Value: string(OpKindDeploy)}, "status": &types.AttributeValueMemberS{Value: string(OpRunning)},
		"direction": &types.AttributeValueMemberS{Value: string(DirectionForward)}, "revision": &types.AttributeValueMemberN{Value: "3"},
		"strategy": &types.AttributeValueMemberS{Value: "canary"},
	}
	var op Op
	if err := attributevalue.UnmarshalMap(row, &op); err != nil || op.Kind != OpKindDeploy || op.Status != OpRunning || op.Revision != 3 {
		t.Fatalf("op = %+v (%v)", op, err)
	}
	var jb Op
	if err := json.Unmarshal([]byte(`{"strategy":"canary","releaseSha":"abc"}`), &jb); err != nil || jb.ReleaseSHA != "abc" {
		t.Fatalf("json op = %+v (%v)", jb, err)
	}
}
