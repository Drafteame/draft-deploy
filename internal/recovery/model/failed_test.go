package model

import (
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// FAILED is final, so no command resumes, cancels or takes over such an op.
func TestOpFailedIsFinalAndNamed(t *testing.T) {
	t.Parallel()
	if OpFailed != "FAILED" || !OpFailed.IsFinal() {
		t.Fatalf("OpFailed = %q final=%t", OpFailed, OpFailed.IsFinal())
	}
}

// The only way to FAILED: forward direction, from PENDING or RUNNING.
func TestCanFailOnlyForwardFromPendingOrRunning(t *testing.T) {
	t.Parallel()
	all := []OpStatus{OpPending, OpRunning, OpBlocked, OpRollingBack, OpSucceeded, OpRolledBack, OpCancelled, OpAdopted, OpFailed}
	for _, dir := range []Direction{DirectionForward, DirectionRollback, ""} {
		for _, from := range all {
			want := dir == DirectionForward && (from == OpPending || from == OpRunning)
			if got := CanFail(from, dir); got != want {
				t.Errorf("CanFail(%s, %q) = %t, want %t", from, dir, got, want)
			}
		}
	}
}

func TestFailReasonValid(t *testing.T) {
	t.Parallel()
	for _, r := range []FailReason{FailVerifiedNotApplied, FailPreflightRefused} {
		if !r.Valid() {
			t.Errorf("%q must be valid", r)
		}
	}
	for _, r := range []FailReason{"", "verified_not_applied", "STEP_REJECTED", FailReason("DRIFT")} {
		if r.Valid() {
			t.Errorf("%q must not be valid", r)
		}
	}
	if string(FailVerifiedNotApplied) != "VERIFIED_NOT_APPLIED" || string(FailPreflightRefused) != "PREFLIGHT_REFUSED" {
		t.Fatal("fail reason wire values changed")
	}
}

// failReason and failedStep are additive: a FAILED op round-trips, every other
// row (and an old one) keeps its shape without them.
func TestOpFailedFieldsRoundTripAndOmit(t *testing.T) {
	t.Parallel()
	in := Op{Kind: OpKindDeploy, Status: OpFailed, Direction: DirectionForward, Revision: 4, FailReason: FailVerifiedNotApplied, FailedStep: 9, BaseGeneration: 12}
	av, err := attributevalue.MarshalMap(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := av["status"].(*types.AttributeValueMemberS).Value; got != "FAILED" {
		t.Fatalf("status = %q", got)
	}
	if got := av["failReason"].(*types.AttributeValueMemberS).Value; got != "VERIFIED_NOT_APPLIED" {
		t.Fatalf("failReason = %q", got)
	}
	if got := av["failedStep"].(*types.AttributeValueMemberN).Value; got != "9" {
		t.Fatalf("failedStep = %q", got)
	}
	// FAILED never carries generation fields: closedGeneration stays absent.
	if _, ok := av["closedGeneration"]; ok {
		t.Fatal("a FAILED op has no closedGeneration")
	}
	var back Op
	if err := attributevalue.UnmarshalMap(av, &back); err != nil || !reflect.DeepEqual(in, back) {
		t.Fatalf("round trip: %+v (%v)", back, err)
	}
	zero, err := attributevalue.MarshalMap(Op{Status: OpRunning, Direction: DirectionForward})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"failReason", "failedStep"} {
		if _, ok := zero[k]; ok {
			t.Fatalf("empty %s must be omitted", k)
		}
	}
	// Compatibility: an old row without the attributes decodes as before.
	old := map[string]types.AttributeValue{
		"status":    &types.AttributeValueMemberS{Value: "BLOCKED"},
		"direction": &types.AttributeValueMemberS{Value: "FORWARD"},
	}
	var o Op
	if err := attributevalue.UnmarshalMap(old, &o); err != nil || o.Status != OpBlocked || o.FailReason != "" || o.FailedStep != 0 {
		t.Fatalf("old row: %+v (%v)", o, err)
	}
}
