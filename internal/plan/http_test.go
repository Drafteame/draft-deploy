package plan

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
)

func TestCompareHTTPUsesSemanticRouteDiff(t *testing.T) {
	desired := httpapi.Desired{Name: "dev-service", Routes: []httpapi.Route{{Key: "GET /new", FunctionARN: "arn:lambda:new:live"}}}
	observed := httpapi.Observed{APIID: "api", OwnershipConfirmed: true, Stage: "$default", ActiveDeployment: "old", Routes: []httpapi.ObservedRoute{{RouteKey: "GET /old", Target: "integrations/i1"}}, Integrations: []httpapi.ObservedIntegration{{ID: "i1", FunctionARN: "arn:lambda:old:live"}}}
	changes, warnings := CompareHTTP(desired, observed)
	if len(changes) != 2 {
		t.Fatalf("got %d changes, want route delete and create", len(changes))
	}
	if len(warnings) != 1 || warnings[0].Code != "cors-unverified" {
		t.Fatalf("warnings = %+v, want only cors-unverified", warnings)
	}
	for _, w := range warnings {
		if w.Code == "active-deployment-unverified" {
			t.Fatalf("the route diff replaces the active-deployment-unverified warning")
		}
	}
}

func TestHTTPRoutesUnchangedListsTheDeclaredLiveRoutes(t *testing.T) {
	desired := httpapi.Desired{Routes: []httpapi.Route{{Key: "GET /a"}, {Key: "GET /new"}}}
	observed := httpapi.Observed{APIID: "api", Routes: []httpapi.ObservedRoute{{RouteKey: "GET /a"}, {RouteKey: "GET /old"}}}
	got := HTTPRoutesUnchanged(desired, observed)
	if len(got) != 1 || got[0].Name != "GET /a" || got[0].Type != "HTTP route" {
		t.Fatalf("unchanged = %+v, want only GET /a", got)
	}
}
