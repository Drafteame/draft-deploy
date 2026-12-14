package model

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Step.Function is additive (contract-14): set values round-trip, an empty one
// is not stored, and a row written before it existed decodes with Function "".
// There is no fallback that guesses the function of such a row.
func TestStepFunctionRoundTripOmitAndOldRow(t *testing.T) {
	t.Parallel()
	in := Step{Kind: StepUpdateCode, Status: StepIntent, Desired: `{"sha":"abc"}`, Function: "api"}
	av, err := attributevalue.MarshalMap(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := av["function"].(*types.AttributeValueMemberS).Value; got != "api" {
		t.Fatalf("function = %q", got)
	}
	var back Step
	if err := attributevalue.UnmarshalMap(av, &back); err != nil || !reflect.DeepEqual(in, back) {
		t.Fatalf("round trip: %+v (%v)", back, err)
	}
	// A global step (ENSURE_IAM, RECONCILE_HTTP_API, TAKEOVER, ADOPT) has no function: nothing is stored.
	zero, err := attributevalue.MarshalMap(Step{Kind: StepEnsureIAM, Status: StepConfirmed})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := zero["function"]; ok {
		t.Fatal("an empty function must be omitted")
	}
	j, err := json.Marshal(Step{Kind: StepEnsureIAM})
	if err != nil || strings.Contains(string(j), `"function"`) {
		t.Fatalf("json must omit an empty function: %s (%v)", j, err)
	}
	// An old row (no `function` attribute) decodes the same, with Function "".
	old := map[string]types.AttributeValue{
		"kind":    &types.AttributeValueMemberS{Value: "UPDATE_CODE"},
		"status":  &types.AttributeValueMemberS{Value: "CONFIRMED"},
		"desired": &types.AttributeValueMemberS{Value: `{"sha":"abc"}`},
	}
	var o Step
	if err := attributevalue.UnmarshalMap(old, &o); err != nil || o.Function != "" || o.Kind != StepUpdateCode || o.Desired != `{"sha":"abc"}` {
		t.Fatalf("old row: %+v (%v)", o, err)
	}
}
