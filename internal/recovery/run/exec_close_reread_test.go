package run

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
)

func fnSnap(state, lastUpdate string) model.FunctionSnapshot {
	return model.FunctionSnapshot{Exists: true, State: state, LastUpdateStatus: lastUpdate, AliasRevID: "rev-" + state}
}

// A function that is still Pending in the first reading is read again on the second pass.
func TestUnsettledTargetsRereadsPendingFunctions(t *testing.T) {
	prev := model.Snapshot{Functions: map[string]model.FunctionSnapshot{
		"a": fnSnap("Pending", "InProgress"),
		"b": fnSnap("Active", "Successful"),
	}}
	targets := []observe.Target{{Key: "a", Name: "a"}, {Key: "b", Name: "b"}}
	got := unsettledTargets(prev, targets)
	if len(got) != 1 || got[0].Key != "a" {
		t.Fatalf("reread = %+v, want only a", got)
	}
}

// A provisioned concurrency still IN_PROGRESS keeps its function unsettled.
func TestUnsettledTargetsRereadsProvisionedInProgress(t *testing.T) {
	fs := fnSnap("Active", "Successful")
	fs.ProvisionedConcurrency = new(int32)
	fs.ProvisionedStatus = "IN_PROGRESS"
	prev := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": fs}}
	got := unsettledTargets(prev, []observe.Target{{Key: "a", Name: "a"}})
	if len(got) != 1 {
		t.Fatalf("reread = %+v, want a", got)
	}
}

// A target missing from the first reading is always read.
func TestUnsettledTargetsRereadsMissingTargets(t *testing.T) {
	prev := model.Snapshot{Functions: map[string]model.FunctionSnapshot{}}
	got := unsettledTargets(prev, []observe.Target{{Key: "new", Name: "new"}})
	if len(got) != 1 {
		t.Fatalf("reread = %+v, want new", got)
	}
}

// Drift during the wait: a function that changed in the second pass and was already settled in the
// first is NOT read again, so the merged reading keeps the first state (accepted gap, see DEV-1503).
// A pending function that changed is taken from the fresh reading.
func TestMergeReadingsKeepsSettledAndTakesFreshPending(t *testing.T) {
	prev := model.Snapshot{Functions: map[string]model.FunctionSnapshot{
		"settled": fnSnap("Active", "Successful"),
		"pending": fnSnap("Pending", "InProgress"),
	}}
	targets := []observe.Target{{Key: "settled", Name: "settled"}, {Key: "pending", Name: "pending"}}
	reread := unsettledTargets(prev, targets)
	fresh := model.Snapshot{Functions: map[string]model.FunctionSnapshot{
		"pending": fnSnap("Active", "Successful"),
	}}
	merged := mergeReadings(prev, fresh, reread)
	if merged.Functions["pending"].State != "Active" {
		t.Fatalf("pending not taken from the fresh reading: %+v", merged.Functions["pending"])
	}
	if merged.Functions["settled"].AliasRevID != "rev-Active" {
		t.Fatalf("settled reading changed: %+v", merged.Functions["settled"])
	}
}
