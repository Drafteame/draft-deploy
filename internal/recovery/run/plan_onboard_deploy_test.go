package run

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Only the first deploy after the onboarding looks for a mapping Serverless left on the unqualified function (DEV-1390).
func TestSyncInputLooksForDuplicatesOnlyInTheFirstDeployAfterTheOnboarding(t *testing.T) {
	gen := func(g int64) *int64 { return &g }
	cases := []struct {
		name string
		base *int64
		want bool
	}{
		{"the generation the onboarding leaves", gen(model.OnboardGeneration), true},
		{"a later generation", gen(model.OnboardGeneration + 1), false},
		{"no generation read", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pi := planInput{manifest: model.Manifest{BaseGeneration: c.base, Functions: map[string]model.ManifestFunction{
				"f": {Name: "svc-f", Config: map[string]model.ManifestField{"events": {Action: model.FieldSet, Value: []any{map[string]any{"sqs": map[string]any{"arn": "arn:aws:sqs:us-east-1:1:q"}}}}}},
			}}}
			in, ok := pi.syncInput("f")
			if !ok || in.OnboardDeploy != c.want {
				t.Fatalf("syncInput ok=%v OnboardDeploy=%v, want %v", ok, in.OnboardDeploy, c.want)
			}
		})
	}
}
