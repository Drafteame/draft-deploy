package plan

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/httpapi"
)

// listOnlyGateway serves a fixed list of APIs; any other call would panic on the
// nil embedded interface, which proves the name rule reads nothing else.
type listOnlyGateway struct {
	httpapi.APIGatewayV2
	apis []httpapi.API
}

func (g listOnlyGateway) ListAPIs(context.Context, string) (httpapi.APIPage, error) {
	return httpapi.APIPage{Items: g.apis}, nil
}

// resources.httpApi is found by name in plan (observeHTTPAPIResource) and in
// deploy (Preflight, through httpapi.ResolveByName). Both must agree.
func TestResourcesHTTPAPIPlanAndDeployShareTheNameRule(t *testing.T) {
	const name = "orders-dev-http"
	managed := func(id string) httpapi.API {
		return httpapi.API{ID: id, Name: name, ManagedBy: config.ManagedBy}
	}
	tests := []struct {
		name      string
		apis      []httpapi.API
		wantFound bool
		wantErr   error
		wantText  string
	}{
		{name: "no match", apis: []httpapi.API{{ID: "x", Name: "other", ManagedBy: config.ManagedBy}}},
		{name: "one managed match", apis: []httpapi.API{managed("api-1")}, wantFound: true},
		{name: "one match without the tag", apis: []httpapi.API{{ID: "api-1", Name: name}}, wantErr: httpapi.ErrAPINotManaged, wantText: `HTTP API "orders-dev-http" exists but is not managed by draft-deploy`},
		{name: "several matches", apis: []httpapi.API{managed("a"), managed("b")}, wantErr: httpapi.ErrAmbiguousAPI, wantText: `ambiguous HTTP API "orders-dev-http": candidates=`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := listOnlyGateway{apis: tt.apis}
			observation, found, planErr := observeHTTPAPIResource(context.Background(), client, name)
			_, deployErr := httpapi.Preflight(context.Background(), client, httpapi.Desired{Name: name, Owned: true})

			if tt.wantErr == nil {
				if planErr != nil || deployErr != nil || found != tt.wantFound {
					t.Fatalf("plan found=%v err=%v, deploy err=%v, want found=%v", found, planErr, deployErr, tt.wantFound)
				}
				if tt.wantFound && (!observation.Exists || observation.ManagedBy != config.ManagedBy || observation.Name != name) {
					t.Fatalf("observation = %+v", observation)
				}
				return
			}
			for label, err := range map[string]error{"plan": planErr, "deploy": deployErr} {
				if !errors.Is(err, tt.wantErr) || !strings.Contains(err.Error(), tt.wantText) {
					t.Fatalf("%s err = %v, want %v containing %q", label, err, tt.wantErr, tt.wantText)
				}
			}
			if planErr.Error() != deployErr.Error() {
				t.Fatalf("plan and deploy differ:\nplan:   %v\ndeploy: %v", planErr, deployErr)
			}
		})
	}
}
