package run

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
)

// A deploy records who ran it, the branch and what triggered it, and when it closed, in the OP row it creates and closes.
func TestDeployRecordsActorBranchTriggerAndClosedAt(t *testing.T) {
	e, h1 := cbvService(t)
	in := withRequest(e.execInput(h1, "xr1"), "r1")
	in.ReleaseSHA, in.Actor, in.Branch, in.Trigger = pcSHA1, "  octocat ", " feat/live-owner\n", "manual"
	if rep, err := Deploy(t.Context(), e.cbvDeps(pcMetrics(nil)), in); err != nil {
		t.Fatalf("%v %+v", err, rep)
	}
	op := pcOpClosedAt(t, e, 2)
	if op.Actor != "octocat" || op.Branch != "feat/live-owner" || op.Trigger != "manual" {
		t.Fatalf("actor/branch/trigger = %q/%q/%q", op.Actor, op.Branch, op.Trigger)
	}
	if op.ClosedAt <= 0 {
		t.Fatalf("closedAt = %d, want the close time", op.ClosedAt)
	}
}

// Without them the attributes are not written: the rows stay as before the fields existed.
func TestDeployWithoutActorBranchTriggerWritesNoAttribute(t *testing.T) {
	e, h1 := cbvService(t)
	if rep, err := pcDeployV(t, e, h1, pcSHA1, "", "r1", nil); err != nil {
		t.Fatalf("%v %+v", err, rep)
	}
	item, err := attributevalue.MarshalMap(pcOpClosedAt(t, e, 2))
	if err != nil {
		t.Fatal(err)
	}
	for _, attr := range []string{"actor", "branch", "trigger"} {
		if _, ok := item[attr]; ok {
			t.Errorf("an empty %s wrote an attribute: %v", attr, item[attr])
		}
	}
}
