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
	// The opt-in of the recoverable deploy is the one field with no production
	// default: nil means OFF, and DefaultDeps must never turn it on (the default
	// deploy has to stay what main does).
	if d.Recovery != nil {
		t.Error("DefaultDeps().Recovery is set: the recoverable mode must be opt-in, off by default")
	}
	// A new field must be added here on purpose, with its production default (or
	// with the reason it has none, as Recovery).
	// NewRoleReader is the IAM reader of the execution role check: its production default is the account's IAM.
	if d.NewRoleReader == nil {
		t.Error("DefaultDeps().NewRoleReader is nil: the execution role check would have no IAM reader")
	}
	if n := reflect.TypeOf(d).NumField(); n != 7 {
		t.Errorf("Deps has %d fields, this test knows 7: give the new one a production default and check it here", n)
	}
}
