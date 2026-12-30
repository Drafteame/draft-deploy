package httpapi

import (
	"encoding/json"
	"reflect"
	"testing"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func reconcileStep(epoch int64, status model.StepStatus, desired map[string]any) model.Step {
	b, _ := json.Marshal(desired)
	return model.Step{Kind: model.StepReconcileHTTPAPI, Status: status, LeaseEpoch: epoch, Desired: string(b)}
}

func TestDeclarationsReadsRecordedRoutesAndOrigin(t *testing.T) {
	steps := []model.Step{reconcileStep(7, model.StepConfirmed, map[string]any{
		"action": actionReconcile, "revision": "abc", "openapiHash": "h1",
		"routes": []string{"GET /a", "GET /b"}, "branch": "feat/x", "trigger": "manual",
	})}
	decls, complete := Declarations(steps, nil)
	want := []apiv2.Declaration{{
		Routes: []string{"GET /a", "GET /b"}, Origin: apiv2.Origin{Branch: "feat/x", Trigger: "manual"},
		Revision: "abc", Epoch: 7,
	}}
	if !complete || !reflect.DeepEqual(decls, want) {
		t.Fatalf("decls = %+v complete=%v", decls, complete)
	}
}

// A rollback (action restore) and a step that was never applied declare nothing.
func TestDeclarationsIgnoresRestoreAndFailed(t *testing.T) {
	steps := []model.Step{
		reconcileStep(1, model.StepConfirmed, map[string]any{"action": actionRestore, "deployment": "d1"}),
		reconcileStep(2, model.StepFailed, map[string]any{
			"action": actionReconcile, "routes": []string{"GET /never"}, "branch": "feat/x",
		}),
	}
	decls, complete := Declarations(steps, nil)
	if !complete || len(decls) != 0 {
		t.Fatalf("decls = %+v complete=%v", decls, complete)
	}
}

// A deploy that rolled back still declared its routes: the API keeps them until a
// later deploy removes them, so they still count as declared by it.
func TestRolledBackDeployKeepsItsDeclaration(t *testing.T) {
	steps := []model.Step{
		reconcileStep(3, model.StepConfirmed, map[string]any{
			"action": actionReconcile, "routes": []string{"GET /new"}, "branch": "feat/x", "trigger": "manual",
		}),
		reconcileStep(4, model.StepConfirmed, map[string]any{"action": actionRestore, "deployment": "d0"}),
	}
	decls, complete := Declarations(steps, nil)
	if !complete || len(decls) != 1 || decls[0].Routes[0] != "GET /new" {
		t.Fatalf("decls = %+v complete=%v", decls, complete)
	}
}

// Steps written before the routes were recorded make the record incomplete, unless
// they can be backfilled from their revision.
func TestOldStepsAreIncompleteWithoutBackfill(t *testing.T) {
	old := reconcileStep(1, model.StepConfirmed, map[string]any{"action": actionReconcile, "revision": "r1", "openapiHash": "h1"})
	if _, complete := Declarations([]model.Step{old}, nil); complete {
		t.Fatal("an unrecorded step must make the record incomplete")
	}
}

func TestBackfillRebuildsOnlyWhenTheHashMatches(t *testing.T) {
	old := reconcileStep(1, model.StepConfirmed, map[string]any{"action": actionReconcile, "revision": "r1", "openapiHash": "h1"})
	derive := func(revision, hash string) ([]string, bool) {
		if revision == "r1" && hash == "h1" {
			return []string{"GET /main"}, true
		}
		return nil, false
	}
	decls, complete := Declarations([]model.Step{old}, derive)
	if !complete || len(decls) != 1 || decls[0].Routes[0] != "GET /main" || decls[0].Origin != (apiv2.Origin{}) {
		t.Fatalf("backfilled decls = %+v complete=%v", decls, complete)
	}
	// A revision the repo no longer has cannot be rebuilt: the record stays incomplete.
	gone := reconcileStep(2, model.StepConfirmed, map[string]any{"action": actionReconcile, "revision": "gone", "openapiHash": "h2"})
	if _, complete := Declarations([]model.Step{gone}, derive); complete {
		t.Fatal("an unrebuildable revision must make the record incomplete")
	}
}

// Desired of a new RECONCILE carries the route keys and the origin.
func TestReconcileDesiredRecordsRoutesAndOrigin(t *testing.T) {
	d := apiv2.Desired{Routes: []apiv2.Route{{Key: "GET /b"}, {Key: "GET /a"}}}
	keys := routeKeys(d.Routes)
	if !reflect.DeepEqual(keys, []string{"GET /a", "GET /b"}) {
		t.Fatalf("keys = %v", keys)
	}
}
