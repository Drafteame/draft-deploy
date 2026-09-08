package plan

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
)

func TestCompareHTTPUsesSemanticRouteAndWarnsOnActiveDeployment(t *testing.T) {
	desired := httpapi.Desired{Name: "dev-service", Routes: []httpapi.Route{{Key: "GET /new", FunctionARN: "arn:lambda:new:live"}}}
	observed := httpapi.Observed{APIID: "api", OwnershipConfirmed: true, Stage: "$default", ActiveDeployment: "old", Routes: []httpapi.ObservedRoute{{RouteKey: "GET /old", Target: "integrations/i1"}}, Integrations: []httpapi.ObservedIntegration{{ID: "i1", FunctionARN: "arn:lambda:old:live"}}}
	changes, warnings := CompareHTTP(desired, observed)
	if len(changes) != 2 {
		t.Fatalf("got %d changes, want route delete and create", len(changes))
	}
	if len(warnings) != 2 {
		t.Fatalf("got %d warnings, want CORS and active deployment", len(warnings))
	}
}
