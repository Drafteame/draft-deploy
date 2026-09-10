package resources

import (
	"context"
	"github.com/Drafteame/draft-deploy/internal/config"
	"testing"
)

type fakeAPI struct {
	apis    []API
	created int
}

func (f *fakeAPI) FindAPI(context.Context, string) ([]API, error) { return f.apis, nil }
func (f *fakeAPI) CreateAPI(_ context.Context, name string, _ map[string]string) (API, error) {
	f.created++
	return API{ID: "api-new", Name: name, ManagedBy: config.ManagedBy}, nil
}
func TestEnsureAPICreatesOnceAndRejectsAmbiguity(t *testing.T) {
	f := &fakeAPI{}
	api, created, err := EnsureAPI(context.Background(), f, "orders", "dev", config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "http"})
	if err != nil || !created || api.ID != "api-new" {
		t.Fatalf("api=%v created=%v err=%v", api, created, err)
	}
	f.apis = []API{{ID: "1"}, {ID: "2"}}
	if _, _, err := EnsureAPI(context.Background(), f, "orders", "dev", config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "http"}); err == nil {
		t.Fatal("expected ambiguity")
	}
}
