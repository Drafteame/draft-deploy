package httpapi

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

const (
	routeA = "GET /a"
	routeS = "GET /suggestions"
)

// countingOwner returns res and counts how many times the ledger was asked.
func countingOwner(res Resolution, calls *int) Owner {
	return func(context.Context, []string) (Resolution, error) {
		*calls++
		return res, nil
	}
}

// Nothing is dropped: the ledger is not read at all.
func TestPreflightDoesNotAskTheOwnerWhenNothingIsDropped(t *testing.T) {
	fake := newGuardFake(live(nil, routeA))
	calls := 0
	desired := adoptedDesired(routeA)
	desired.Owner = countingOwner(Resolution{}, &calls)
	got, err := Preflight(context.Background(), fake, desired)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 || got.Resolved != nil {
		t.Fatalf("owner asked %d time(s) with nothing to drop; resolved=%v", calls, got.Resolved)
	}
	if !got.Preflighted {
		t.Fatal("preflight must mark the state as checked")
	}
}

// A live route the PKL drops: the ledger is asked once, and the second preflight of the same state does not ask again.
func TestPreflightAsksTheOwnerOnceAndRemovesWhatItProves(t *testing.T) {
	fake := newGuardFake(live(nil, routeA, routeS))
	calls := 0
	desired := adoptedDesired(routeA)
	desired.Owner = countingOwner(Resolution{Removable: []string{routeS}}, &calls)
	got, err := Preflight(context.Background(), fake, desired)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Preflight(context.Background(), fake, got)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("owner asked %d times, want 1", calls)
	}
	if !reflect.DeepEqual(again.RoutesToRemove, []string{routeS}) {
		t.Fatalf("RoutesToRemove = %v", again.RoutesToRemove)
	}
}

// A route whose owner is unknown blocks, and the error names the route and the reason.
func TestPreflightBlocksAnUnresolvedRouteAndNamesIt(t *testing.T) {
	fake := newGuardFake(live(nil, routeA, routeS))
	calls := 0
	desired := adoptedDesired(routeA)
	desired.Owner = countingOwner(Resolution{Unresolved: map[string]string{routeS: "time limit of 60s reached"}}, &calls)
	_, err := Preflight(context.Background(), fake, desired)
	if err == nil {
		t.Fatal("want the unresolved route to block")
	}
	msg := err.Error()
	for _, want := range []string{routeS, "time limit of 60s reached", "owner of these live routes not determined", "--allow-route-removal"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q lacks %q", msg, want)
		}
	}
}

// With the flag, the owner is not asked and every route the PKL drops goes.
func TestPreflightWithTheFlagDoesNotAskTheOwner(t *testing.T) {
	fake := newGuardFake(live(nil, routeA, routeS))
	calls := 0
	desired := withRouteRemoval(adoptedDesired(routeA))
	desired.Owner = countingOwner(Resolution{}, &calls)
	got, err := Preflight(context.Background(), fake, desired)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("owner asked %d times with the flag", calls)
	}
	if !reflect.DeepEqual(got.RoutesToRemove, []string{routeS}) {
		t.Fatalf("RoutesToRemove = %v", got.RoutesToRemove)
	}
}

// The guard removes only what the resolution proves; authorized routes keep blocking.
func TestGuardRemovesOnlyResolvedRoutes(t *testing.T) {
	observed := Observed{APIID: "api1", Routes: []ObservedRoute{
		{RouteKey: routeA, AuthorizationType: "NONE"},
		{RouteKey: routeS, AuthorizationType: "NONE"},
		{RouteKey: "GET /b", AuthorizationType: "JWT"},
	}}
	desired := Desired{Adopted: true, Routes: routes(routeA)}
	desired.Resolved = &Resolution{Removable: []string{routeS, "GET /b"}}
	err := CheckReimportSafe(observed, nil, desired)
	blocked, ok := err.(*ReimportBlockedError)
	if !ok {
		t.Fatalf("want the authorized route to block, got %v", err)
	}
	if len(blocked.UndeclaredRoutes) != 0 || !reflect.DeepEqual(blocked.AuthorizedRoutes, []string{"GET /b (JWT)"}) {
		t.Fatalf("blocked = %+v", blocked)
	}
	if got := RoutesToRemove(observed, desired); !reflect.DeepEqual(got, []string{routeS, "GET /b"}) {
		t.Fatalf("RoutesToRemove = %v", got)
	}
}
