package httpapi

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

const routeX = "GET /x"

var (
	mainOrigin   = apiv2.Origin{Branch: "main", Trigger: "merge"}
	branchOrigin = apiv2.Origin{Branch: "feat/x", Trigger: "manual"}
)

// declaredStep is a RECONCILE step written with its routes, from a branch (or main when branch is "main").
func declaredStep(epoch int64, branch string, routes ...string) model.Step {
	trigger := "manual"
	if branch == "main" {
		trigger = "merge"
	}
	desired := map[string]any{"action": "reconcile", "revision": fmt.Sprintf("rev-%d", epoch), "openapiHash": "h", "routes": routes, "branch": branch, "trigger": trigger}
	return reconcileStep(epoch, desired)
}

// legacyStep is a RECONCILE step written before the routes were recorded.
func legacyStep(epoch int64) model.Step {
	return reconcileStep(epoch, map[string]any{"action": "reconcile", "revision": fmt.Sprintf("rev-%d", epoch), "openapiHash": fmt.Sprintf("h-%d", epoch)})
}

func reconcileStep(epoch int64, desired map[string]any) model.Step {
	raw := mustJSON(desired)
	return model.Step{Kind: model.StepReconcileHTTPAPI, Status: model.StepConfirmed, Desired: raw, LeaseEpoch: epoch}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// derivesTo rebuilds every legacy step as routes, counting the calls.
func derivesTo(calls *int, routes ...string) Derive {
	return func(string, string) ([]string, bool) {
		*calls++
		return routes, true
	}
}

// Main removes a route from the newest declaration that proves it, and does not read older steps.
func TestMainRemovesTheNewestDeclarationAndStops(t *testing.T) {
	steps := []model.Step{
		declaredStep(3, "feat/x", routeX),
		declaredStep(2, "main", routeX),
		legacyStep(1),
	}
	calls := 0
	res := Resolve(steps, mainOrigin, []string{routeX}, func(string, string) ([]string, bool) {
		calls++
		return nil, false
	}, nil)
	if !reflect.DeepEqual(res.Removable, []string{routeX}) || len(res.Unresolved) != 0 {
		t.Fatalf("resolution = %+v", res)
	}
	if res.Declared[routeX].Origin.Branch != "feat/x" || res.Declared[routeX].Epoch != 3 {
		t.Fatalf("declared by %+v, want the newest branch declaration", res.Declared[routeX])
	}
	if calls != 0 {
		t.Fatalf("older steps were read: %d derive calls", calls)
	}
}

// A branch removes its own route when the newest definition main deployed does not hold it.
func TestBranchRemovesItsOwnRouteWhenTheLastMainDefinitionLacksIt(t *testing.T) {
	steps := []model.Step{declaredStep(4, "feat/x", routeX), declaredStep(3, "main"), declaredStep(2, "main", routeX)}
	res := Resolve(steps, branchOrigin, []string{routeX}, nil, nil)
	if !reflect.DeepEqual(res.Removable, []string{routeX}) || res.Declared[routeX].Origin.Branch != "feat/x" {
		t.Fatalf("resolution = %+v", res)
	}
}

// A branch does not remove a route the newest definition main deployed still holds, even if main held it only before.
func TestBranchKeepsARouteTheLastMainDefinitionHolds(t *testing.T) {
	steps := []model.Step{declaredStep(3, "feat/x", routeX), declaredStep(2, "main", routeX)}
	res := Resolve(steps, branchOrigin, []string{routeX}, nil, nil)
	if len(res.Removable) != 0 || len(res.Unresolved) != 0 {
		t.Fatalf("resolution = %+v", res)
	}
}

// Without any definition of main in the history the branch's route stays blocked, with the reason.
func TestBranchWithoutAnyMainDefinitionIsBlocked(t *testing.T) {
	steps := []model.Step{declaredStep(2, "feat/x", routeX), declaredStep(1, "feat/x", routeX)}
	res := Resolve(steps, branchOrigin, []string{routeX}, nil, nil)
	if len(res.Removable) != 0 || res.Unresolved[routeX] == "" {
		t.Fatalf("resolution = %+v", res)
	}
}

// The first step without origin that holds the route is the cut: the branch stays blocked, one rebuild.
func TestFirstOriginlessStepHoldingTheRouteBlocksTheBranch(t *testing.T) {
	steps := []model.Step{declaredStep(3, "feat/x", routeX), legacyStep(2), declaredStep(1, "feat/x", routeX)}
	calls := 0
	res := Resolve(steps, branchOrigin, []string{routeX}, derivesTo(&calls, routeX), nil)
	if len(res.Removable) != 0 || calls != 1 {
		t.Fatalf("resolution = %+v, rebuilds = %d", res, calls)
	}
}

// A 500-step history costs one rebuild: the reading stops at the first definition main deployed.
func TestLongHistoryRebuildsOnlyTheCut(t *testing.T) {
	steps := []model.Step{declaredStep(500, "feat/x", routeX)}
	for e := int64(499); e >= 2; e-- {
		steps = append(steps, declaredStep(e, "feat/x"))
	}
	steps = append(steps, legacyStep(1))
	calls := 0
	res := Resolve(steps, branchOrigin, []string{routeX}, derivesTo(&calls), nil)
	if !reflect.DeepEqual(res.Removable, []string{routeX}) || calls != 1 {
		t.Fatalf("resolution = %+v, rebuilds = %d", res, calls)
	}
}

// A branch that redeploys after main declared the route does not remove it, even when its own newest declaration has it.
func TestBranchRedeployDoesNotRemoveWhatMainDeclared(t *testing.T) {
	steps := []model.Step{declaredStep(3, "feat/x", routeX), declaredStep(2, "feat/x"), declaredStep(1, "main", routeX)}
	res := Resolve(steps, branchOrigin, []string{routeX}, nil, nil)
	if len(res.Removable) != 0 || len(res.Unresolved) != 0 {
		t.Fatalf("branch removed main's route: %+v", res)
	}
}

// A declaration rebuilt from an earlier revision has no origin and counts as main.
func TestRebuiltDeclarationCountsAsMain(t *testing.T) {
	steps := []model.Step{declaredStep(2, "feat/x", routeX), legacyStep(1)}
	calls := 0
	res := Resolve(steps, branchOrigin, []string{routeX}, derivesTo(&calls, routeX), nil)
	if len(res.Removable) != 0 {
		t.Fatalf("branch removed a route a rebuilt (main) declaration holds: %+v", res)
	}
	if calls != 1 {
		t.Fatalf("legacy step rebuilt %d times, want 1", calls)
	}
}

// A step that cannot be read might have declared an open route: that route is unresolved, with the reason.
func TestUnreadableStepLeavesOpenRoutesUnresolved(t *testing.T) {
	steps := []model.Step{declaredStep(3, "feat/x", routeX), legacyStep(2)}
	res := Resolve(steps, branchOrigin, []string{routeX}, func(string, string) ([]string, bool) { return nil, false }, nil)
	if len(res.Removable) != 0 {
		t.Fatalf("Removable = %v", res.Removable)
	}
	if res.Unresolved[routeX] == "" {
		t.Fatalf("unresolved = %v", res.Unresolved)
	}
}

// The time limit leaves every open route unresolved, and says so.
func TestTimeLimitLeavesOpenRoutesUnresolved(t *testing.T) {
	steps := []model.Step{declaredStep(3, "main", routeX)}
	res := Resolve(steps, mainOrigin, []string{routeX}, nil, func() bool { return true })
	if len(res.Removable) != 0 || res.Unresolved[routeX] == "" {
		t.Fatalf("resolution = %+v", res)
	}
}

// A route no step declares is neither removable nor unresolved.
func TestUndeclaredRouteIsNeitherRemovableNorUnresolved(t *testing.T) {
	steps := []model.Step{declaredStep(1, "main", routeX)}
	res := Resolve(steps, mainOrigin, []string{"GET /outside"}, nil, nil)
	if len(res.Removable) != 0 || len(res.Unresolved) != 0 {
		t.Fatalf("resolution = %+v", res)
	}
}

// A branch deploy with no branch name owns nothing.
func TestDeployWithoutBranchOwnsNothing(t *testing.T) {
	steps := []model.Step{declaredStep(1, "feat/x", routeX)}
	res := Resolve(steps, apiv2.Origin{Trigger: "manual"}, []string{routeX}, nil, nil)
	if len(res.Removable) != 0 {
		t.Fatalf("Removable = %v", res.Removable)
	}
}
