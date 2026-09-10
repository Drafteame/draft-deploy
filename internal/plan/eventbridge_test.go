package plan

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

func TestCompareEventRulesPreservesUnownedRules(t *testing.T) {
	function := config.ResolvedFunction{AWSName: "svc-dev-fn", Alias: "live", Events: []map[string]any{{"schedule": map[string]any{"name": "tick", "rate": "rate(1 minute)"}}}}
	changes, warnings := CompareEventRules(function, nil)
	if len(warnings) != 0 || len(changes) != 1 || changes[0].Action != Create {
		t.Fatalf("changes=%v warnings=%v", changes, warnings)
	}
	if changes[0].Resource.Name != "svc-dev-fn-schedule-tick" {
		t.Fatalf("resource=%v", changes[0].Resource)
	}
}
