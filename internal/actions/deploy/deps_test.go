package deploy

import (
	"reflect"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
)

// TestDefaultDepsAreTheProductionFunctions: Exec runs with exactly the functions
// it called before the seam existed.
func TestDefaultDepsAreTheProductionFunctions(t *testing.T) {
	d := DefaultDeps()
	same := func(name string, got, want any) {
		t.Helper()
		if reflect.ValueOf(got).Pointer() != reflect.ValueOf(want).Pointer() {
			t.Errorf("DefaultDeps().%s is not the production function", name)
		}
	}
	same("LoadAWSConfig", d.LoadAWSConfig, aws.LoadConfig)
	same("GetAccountID", d.GetAccountID, aws.GetAccountID)
	same("LoadServiceConfig", d.LoadServiceConfig, loadServiceConfig)
	same("BuildAppConfig", d.BuildAppConfig, build.AppConfig)
	if got, ok := d.NewBuilder("/src", "tag", "amd64").(*build.Builder); !ok || !reflect.DeepEqual(got, build.New("/src", "tag", "amd64")) {
		t.Errorf("DefaultDeps().NewBuilder does not return build.New's builder: %#v", d.NewBuilder("/src", "tag", "amd64"))
	}
	// A new field must be added here on purpose, with its production default.
	if n := reflect.TypeOf(d).NumField(); n != 5 {
		t.Errorf("Deps has %d fields, this test knows 5: give the new one a production default and check it here", n)
	}
}
