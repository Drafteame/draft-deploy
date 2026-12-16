package plan

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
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

// openAPIRouteKeys reads the document the way an API Gateway import does: the
// x-amazon-apigateway-any-method extension becomes the route key `ANY <path>`
// and every other operation becomes `<METHOD> <path>`.
func openAPIRouteKeys(t *testing.T, document []byte) []string {
	t.Helper()
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(document, &doc); err != nil {
		t.Fatalf("unmarshal OpenAPI: %v", err)
	}
	var keys []string
	for path, item := range doc.Paths {
		for name := range item {
			method := strings.ToUpper(name)
			switch name {
			case "x-amazon-apigateway-any-method":
				method = "ANY"
			case "get", "put", "post", "delete", "options", "head", "patch", "trace":
			default:
				t.Fatalf("path %s declares %q, which an import does not read as a route", path, name)
			}
			keys = append(keys, method+" "+path)
		}
	}
	sort.Strings(keys)
	return keys
}

// Round trip: the document draft-deploy imports for an ANY route is read back
// by the observer as the same key, and plan reports it UNCHANGED.
func TestCompareHTTPAnyRouteRoundTripIsUnchanged(t *testing.T) {
	service := &config.ServiceConfig{
		Name: "any-probe", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::776658659836:role/test",
		HTTPAPI: &config.HTTPAPIConfig{},
		Functions: map[string]config.FunctionConfig{
			"catchall": {Events: []map[string]any{
				{"httpApi": map[string]any{"path": "/x", "method": "ANY"}},
				{"httpApi": map[string]any{"path": "/y", "method": "GET"}},
			}},
		},
	}
	desired, err := httpapi.Compile(service)
	if err != nil {
		t.Fatalf("Compile() error = %v", err)
	}
	keys := openAPIRouteKeys(t, desired.OpenAPI)
	if want := []string{"ANY /x", "GET /y"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys imported from the document = %v, want %v", keys, want)
	}
	observed := httpapi.Observed{APIID: "api", OwnershipConfirmed: true, Stage: "$default", CORSObserved: true}
	for i, key := range keys {
		id := "i" + string(rune('1'+i))
		observed.Routes = append(observed.Routes, httpapi.ObservedRoute{RouteKey: key, Target: "integrations/" + id})
		var arn string
		for _, route := range desired.Routes {
			if route.Key == key {
				arn = route.FunctionARN
			}
		}
		observed.Integrations = append(observed.Integrations, httpapi.ObservedIntegration{ID: id, FunctionARN: arn})
	}
	changes, _ := CompareHTTP(desired, observed)
	for _, change := range changes {
		if change.Resource.Type == "HTTP route" {
			t.Errorf("route change %s %s, want UNCHANGED", change.Action, change.Resource.Name)
		}
	}
}

func TestCompareHTTPLiveAnyRouteAgainstDeclaredAnyIsUnchanged(t *testing.T) {
	desired := httpapi.Desired{Name: "dev-service", Routes: []httpapi.Route{{Key: "ANY /x", FunctionARN: "arn:lambda:fn:live"}}}
	observed := httpapi.Observed{APIID: "api", OwnershipConfirmed: true, Stage: "$default", CORSObserved: true,
		Routes:       []httpapi.ObservedRoute{{RouteKey: "ANY /x", Target: "integrations/i1"}},
		Integrations: []httpapi.ObservedIntegration{{ID: "i1", FunctionARN: "arn:lambda:fn:live"}}}
	changes, _ := CompareHTTP(desired, observed)
	for _, change := range changes {
		if change.Resource.Type == "HTTP route" {
			t.Errorf("route change %s %s, want UNCHANGED", change.Action, change.Resource.Name)
		}
	}
}

// AWS omits allowCredentials when it is false, so a desired false must compare equal to the absence.
// Before the fix the stage showed a perpetual cors diff and the final plan exited 2 on every run.
func TestCompareHTTPCORSFalseAndEmptyFieldsEqualAWSOmissions(t *testing.T) {
	desired := httpapi.Desired{Name: "dev-service", CORS: map[string]any{
		"allowCredentials": false,
		"allowHeaders":     []any{"*"},
		"allowMethods":     []any{"GET", "POST"},
		"allowOrigins":     []any{"*"},
		"exposeHeaders":    []any{},
		"maxAge":           0,
	}}
	observed := httpapi.Observed{APIID: "api", OwnershipConfirmed: true, Stage: "$default", CORSObserved: true,
		CORS: map[string]any{"allowHeaders": []string{"*"}, "allowMethods": []string{"GET", "POST"}, "allowOrigins": []string{"*"}}}
	changes, _ := CompareHTTP(desired, observed)
	for _, change := range changes {
		if change.Resource.Type == "HTTP stage" {
			t.Fatalf("cors change %+v, want none: AWS omits false and empty fields", change.Diffs)
		}
	}
}

// A real difference still shows: credentials enabled in the PKL but disabled on the stage.
func TestCompareHTTPCORSTrueStillDiffers(t *testing.T) {
	desired := httpapi.Desired{Name: "dev-service", CORS: map[string]any{"allowCredentials": true, "allowOrigins": []any{"*"}}}
	observed := httpapi.Observed{APIID: "api", OwnershipConfirmed: true, Stage: "$default", CORSObserved: true,
		CORS: map[string]any{"allowOrigins": []string{"*"}}}
	changes, _ := CompareHTTP(desired, observed)
	found := false
	for _, change := range changes {
		if change.Resource.Type == "HTTP stage" && len(change.Diffs) == 1 && change.Diffs[0].Field == "cors" {
			found = true
		}
	}
	if !found {
		t.Fatal("allowCredentials true against an absent stage setting: want a cors change")
	}
}
