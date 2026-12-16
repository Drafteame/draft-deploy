package httpapi

import (
	"context"
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/aws/smithy-go"
)

type observerFake struct {
	apis         []APIPage
	routes       []RoutePage
	integrations map[string]ObservedIntegration
	stage        Observed
	stageErr     error
	tokens       []string
}

func (f *observerFake) ListAPIs(_ context.Context, token string) (APIPage, error) {
	f.tokens = append(f.tokens, "api:"+token)
	return f.apis[len(f.tokens)-1], nil
}
func (f *observerFake) GetStage(context.Context, string, string) (Observed, error) {
	return f.stage, f.stageErr
}
func (f *observerFake) ListRoutes(_ context.Context, _ string, token string) (RoutePage, error) {
	return f.routes[len(f.tokens)-len(f.apis)], nil
}
func (f *observerFake) GetIntegration(_ context.Context, _, id string) (ObservedIntegration, error) {
	integration, ok := f.integrations[id]
	if !ok {
		return ObservedIntegration{}, errors.New("missing integration")
	}
	return integration, nil
}
func (*observerFake) UpdateStageAutoDeploy(context.Context, string, string, bool, string) error {
	return nil
}
func (*observerFake) ReimportAPI(context.Context, string, []byte) ([]string, error) { return nil, nil }
func (*observerFake) CreateDeployment(context.Context, string, string) (string, error) {
	return "", nil
}
func (*observerFake) PromoteStage(context.Context, string, string, string) error { return nil }

func TestObserveReadsPaginatedAPIsAndRoutes(t *testing.T) {
	fake := &observerFake{apis: []APIPage{{Items: []API{{ID: "api-1", Name: "dev-platform", ManagedBy: config.ManagedBy}}, Next: "next"}, {Items: []API{{ID: "other", Name: "other"}}}}, routes: []RoutePage{{Items: []ObservedRoute{{ID: "r1", RouteKey: "GET /trace", Target: "integrations/i1"}}}}, integrations: map[string]ObservedIntegration{"i1": {ID: "i1", FunctionARN: "arn:lambda"}}, stage: Observed{Stage: "$default", ActiveDeployment: "d1"}}
	got, err := Observe(context.Background(), fake, Desired{Name: "dev-platform"})
	if err != nil {
		t.Fatal(err)
	}
	if got.APIID != "api-1" || got.ActiveDeployment != "d1" || len(got.Routes) != 1 || len(got.Integrations) != 1 {
		t.Fatalf("unexpected state: %+v", got)
	}
}

func TestObserveRejectsAmbiguousAPI(t *testing.T) {
	fake := &observerFake{apis: []APIPage{{Items: []API{{ID: "a", Name: "same"}, {ID: "b", Name: "same"}}}}}
	if _, err := Observe(context.Background(), fake, Desired{Name: "same"}); err == nil {
		t.Fatal("expected ambiguity error")
	}
}

func TestObserveClassifiesMissingDefaultStage(t *testing.T) {
	fake := &observerFake{apis: []APIPage{{Items: []API{{ID: "api-1", Name: "orders-dev-http"}}}}, stageErr: &smithy.GenericAPIError{Code: "NotFoundException", Message: "missing"}}
	_, err := Observe(context.Background(), fake, Desired{APIID: "api-1", Name: "orders-dev-http"})
	if err == nil || !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("err=%v, want missing-stage classification", err)
	}
}
