package httpapi

import (
	"reflect"
	"testing"
)

const (
	routeA = "GET /a"
	routeB = "GET /b"
	routeS = "GET /suggestions"
)

var (
	mainOrigin   = Origin{Branch: "main", Trigger: "merge"}
	branchX      = Origin{Branch: "feat/x", Trigger: "manual"}
	branchY      = Origin{Branch: "feat/y", Trigger: "manual"}
	deployedFrom = func(o Origin, epoch int64, routes ...string) Declaration {
		return Declaration{Routes: routes, Origin: o, Epoch: epoch}
	}
)

func TestRemovable(t *testing.T) {
	cases := []struct {
		name  string
		decls []Declaration
		check Origin
		lost  []string
		want  []string
	}{
		{
			name:  "a route main declared and left the PKL is removed by main",
			decls: []Declaration{deployedFrom(mainOrigin, 1, routeA)},
			check: mainOrigin, lost: []string{routeA}, want: []string{routeA},
		},
		{
			name:  "a route a branch created is removed by main",
			decls: []Declaration{deployedFrom(branchX, 1, routeS)},
			check: mainOrigin, lost: []string{routeS}, want: []string{routeS},
		},
		{
			name:  "a route with no record is never removed (foreign)",
			decls: nil,
			check: mainOrigin, lost: []string{routeS}, want: nil,
		},
		{
			name:  "a branch never removes what main declared",
			decls: []Declaration{deployedFrom(mainOrigin, 1, routeA)},
			check: branchX, lost: []string{routeA}, want: nil,
		},
		{
			name:  "two branches at once: each only removes its own routes",
			decls: []Declaration{deployedFrom(branchX, 1, routeS), deployedFrom(branchY, 2, routeB)},
			check: branchY, lost: []string{routeS, routeB}, want: []string{routeB},
		},
		{
			name:  "a branch does not remove a route another branch declared",
			decls: []Declaration{deployedFrom(branchX, 1, routeS)},
			check: branchY, lost: []string{routeS}, want: nil,
		},
		{
			name: "the last declaration decides the owner",
			decls: []Declaration{
				deployedFrom(mainOrigin, 1, routeS),
				deployedFrom(branchX, 2, routeS),
			},
			check: branchY, lost: []string{routeS}, want: nil,
		},
		{
			name:  "an incomplete record removes nothing",
			decls: []Declaration{deployedFrom(mainOrigin, 1, routeA)},
			check: mainOrigin, lost: []string{routeA}, want: nil,
		},
		{
			name:  "a deploy with no origin removes nothing",
			decls: []Declaration{deployedFrom(mainOrigin, 1, routeA)},
			check: Origin{}, lost: []string{routeA}, want: nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			complete := c.name != "an incomplete record removes nothing"
			own := NewOwnership(c.check, c.decls, complete)
			if got := own.Removable(c.lost); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("Removable = %v, want %v", got, c.want)
			}
		})
	}
}

func TestNilOwnershipRemovesNothing(t *testing.T) {
	var own *Ownership
	if got := own.Removable([]string{routeA}); got != nil {
		t.Fatalf("nil ownership removed %v", got)
	}
}

// The guard removes a route the record proves and still blocks an authorized route.
func TestGuardRemovesOwnedRouteButNotAuthorized(t *testing.T) {
	observed := Observed{APIID: "api1", Routes: []ObservedRoute{
		{RouteKey: routeS, AuthorizationType: "NONE"},
		{RouteKey: routeB, AuthorizationType: "JWT"},
	}}
	own := NewOwnership(mainOrigin, []Declaration{deployedFrom(branchX, 1, routeS, routeB)}, true)
	desired := Desired{Adopted: true, Ownership: own}
	err := CheckReimportSafe(observed, nil, desired)
	if err == nil {
		t.Fatal("want the authorized route to block")
	}
	blocked := err.(*ReimportBlockedError)
	if len(blocked.UndeclaredRoutes) != 0 {
		t.Fatalf("owned route still blocked: %v", blocked.UndeclaredRoutes)
	}
	if !reflect.DeepEqual(blocked.AuthorizedRoutes, []string{routeB + " (JWT)"}) {
		t.Fatalf("authorized routes = %v", blocked.AuthorizedRoutes)
	}
	if got := RoutesToRemove(observed, desired); !reflect.DeepEqual(got, []string{routeB, routeS}) {
		t.Fatalf("RoutesToRemove = %v", got)
	}
}

// A route with no record still blocks, as before.
func TestGuardBlocksForeignRoute(t *testing.T) {
	observed := Observed{APIID: "api1", Routes: []ObservedRoute{{RouteKey: routeS, AuthorizationType: "NONE"}}}
	desired := Desired{Adopted: true, Ownership: NewOwnership(mainOrigin, nil, true)}
	err := CheckReimportSafe(observed, nil, desired)
	blocked, ok := err.(*ReimportBlockedError)
	if !ok || !reflect.DeepEqual(blocked.UndeclaredRoutes, []string{routeS}) {
		t.Fatalf("want %s blocked, got %v", routeS, err)
	}
}
