package httpapi

import (
	"context"
	"testing"
)

type reimportFake struct{ warnings []string }

func (f *reimportFake) ListAPIs(context.Context, string) (APIPage, error) { return APIPage{}, nil }
func (*reimportFake) GetStage(context.Context, string, string) (Observed, error) {
	return Observed{}, nil
}
func (*reimportFake) ListRoutes(context.Context, string, string) (RoutePage, error) {
	return RoutePage{}, nil
}
func (*reimportFake) GetIntegration(context.Context, string, string) (ObservedIntegration, error) {
	return ObservedIntegration{}, nil
}
func (*reimportFake) UpdateStageAutoDeploy(context.Context, string, string, bool, string) error {
	return nil
}
func (f *reimportFake) ReimportAPI(context.Context, string, []byte) ([]string, error) {
	return f.warnings, nil
}
func (*reimportFake) CreateDeployment(context.Context, string, string) (string, error) {
	return "", nil
}
func (*reimportFake) PromoteStage(context.Context, string, string, string) error { return nil }

func TestReimportAllowsOnlyKnownAdoptedWarning(t *testing.T) {
	for _, test := range []struct {
		name     string
		warnings []string
		adopted  bool
		wantErr  bool
	}{
		{"clean", nil, false, false},
		{"known adopted", []string{KnownCFNTagsWarning}, true, false},
		{"known new", []string{KnownCFNTagsWarning}, false, true},
		{"unknown", []string{"route warning"}, true, true},
		{"mixed", []string{KnownCFNTagsWarning, "route warning"}, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ReimportApi(context.Background(), &reimportFake{warnings: test.warnings}, Desired{APIID: "api-1", OpenAPI: []byte("{}")}, test.adopted)
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestReimportRejectsSimilarTagWarning(t *testing.T) {
	err := ReimportApi(context.Background(), &reimportFake{warnings: []string{"Unable to update tags: Invalid tag key. Tag keys cannot start with 'AWS:' (case insensitive) Ignoring."}}, Desired{APIID: "api-1", OpenAPI: []byte("{}")}, true)
	if err == nil {
		t.Fatal("expected warning with different casing to remain rejected")
	}
}
