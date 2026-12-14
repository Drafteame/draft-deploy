package httpapi

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

// nameFake serves a fixed list of APIs to every consumer of the name rule.
type nameFake struct {
	reconcileFake
	apis []API
}

func (f *nameFake) ListAPIs(context.Context, string) (APIPage, error) {
	return APIPage{Items: f.apis}, nil
}
func (f *nameFake) GetStage(context.Context, string, string) (Observed, error) {
	return Observed{Stage: "$default"}, nil
}
func (f *nameFake) ListAuthorizers(context.Context, string, string) (AuthorizerPage, error) {
	return AuthorizerPage{}, nil
}

// TestNameResolutionIsTheSameInPlanAndDeploy runs the three consumers of the
// name rule (plan's resolveAPI, deploy's Preflight and Reconcile) on one table.
func TestNameResolutionIsTheSameInPlanAndDeploy(t *testing.T) {
	managed := func(id string) API { return API{ID: id, Name: "dev-orders", ManagedBy: config.ManagedBy} }
	tests := []struct {
		name       string
		apis       []API
		apiID      string
		wantID     string // API the rule resolves to; empty when none
		wantErr    error  // sentinel, nil for success
		wantText   string
		createsNew bool // no API with the name and no apiId
	}{
		{name: "apiId fixed skips the ownership check", apis: []API{{ID: "legacy", Name: "dev-orders"}}, apiID: "legacy", wantID: "legacy"},
		{name: "apiId fixed with other APIs of the same name", apis: []API{{ID: "legacy", Name: "dev-orders"}, {ID: "stale", Name: "dev-orders"}}, apiID: "legacy", wantID: "legacy"},
		{name: "no match without apiId", apis: []API{{ID: "x", Name: "other", ManagedBy: config.ManagedBy}}, wantErr: ErrAPINotFound, createsNew: true},
		{name: "one managed match", apis: []API{managed("api-1")}, wantID: "api-1"},
		{name: "one unmanaged match", apis: []API{{ID: "api-1", Name: "dev-orders"}}, wantErr: ErrAPINotManaged, wantText: `HTTP API "dev-orders" exists but is not managed by draft-deploy`},
		{name: "several matches", apis: []API{managed("a"), managed("b")}, wantErr: ErrAmbiguousAPI, wantText: `ambiguous HTTP API "dev-orders": candidates=`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired := Desired{APIID: tt.apiID, Name: "dev-orders", Stage: "$default", OpenAPI: []byte(`{}`), Hash: "h"}
			fake := &nameFake{apis: tt.apis}

			planAPI, planErr := resolveAPI(context.Background(), fake, desired)
			_, preflightErr := Preflight(context.Background(), fake, desired)
			var reconcileErr error
			if tt.wantErr == nil || tt.wantErr != ErrAPINotFound {
				// Reconcile creates a missing API only when the client can; the other
				// outcomes must be the same error text as plan.
				_, reconcileErr = Reconcile(context.Background(), fake, fake, desired, "rev", nil)
			}

			switch {
			case tt.wantErr == nil:
				if planErr != nil || planAPI.ID != tt.wantID {
					t.Fatalf("plan: api=%+v err=%v, want %s", planAPI, planErr, tt.wantID)
				}
				if preflightErr != nil {
					t.Fatalf("preflight err=%v", preflightErr)
				}
			case tt.wantErr == ErrAPINotFound:
				// plan reports CREATE, preflight allows the creation.
				if !errors.Is(planErr, ErrAPINotFound) || preflightErr != nil {
					t.Fatalf("plan err=%v preflight err=%v, want not found (create) and no preflight error", planErr, preflightErr)
				}
			default:
				for label, err := range map[string]error{"plan": planErr, "preflight": preflightErr, "reconcile": reconcileErr} {
					if !errors.Is(err, tt.wantErr) || !strings.Contains(err.Error(), tt.wantText) {
						t.Fatalf("%s err=%v, want %v containing %q", label, err, tt.wantErr, tt.wantText)
					}
				}
				if planErr.Error() != preflightErr.Error() {
					t.Fatalf("plan and preflight differ:\nplan: %v\npreflight: %v", planErr, preflightErr)
				}
			}
		})
	}
}

func TestResolveByNameTypedErrors(t *testing.T) {
	fake := &nameFake{apis: []API{{ID: "a", Name: "n"}, {ID: "b", Name: "n"}}}
	var ambiguous *AmbiguousAPIError
	if _, _, err := ResolveByName(context.Background(), fake, "n"); !errors.As(err, &ambiguous) || len(ambiguous.Candidates) != 2 {
		t.Fatalf("err = %v", err)
	}
	fake.apis = []API{{ID: "a", Name: "n"}}
	var unmanaged *UnmanagedAPIError
	if _, _, err := ResolveByName(context.Background(), fake, "n"); !errors.As(err, &unmanaged) {
		t.Fatalf("err = %v", err)
	}
}
