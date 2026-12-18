package prepare

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// A function without tracing in the PKL carries no tracing key, so the planner leaves what the function has.
func TestManifestConfigEmitsTracingOnlyWhenSet(t *testing.T) {
	if _, ok := manifestConfig(config.ResolvedFunction{}, nil)["tracing"]; ok {
		t.Fatal("tracing is in the manifest although the PKL does not set it")
	}
	for _, mode := range []string{"Active", "PassThrough"} {
		f, ok := manifestConfig(config.ResolvedFunction{Tracing: mode}, nil)["tracing"]
		if !ok || f.Action != model.FieldSet || f.Value != mode {
			t.Fatalf("%s: field = %+v (present %v)", mode, f, ok)
		}
	}
}
