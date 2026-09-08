package plan

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

func TestCompareLambdaOnlyReportsMeaningfulConfiguration(t *testing.T) {
	memory := 1024
	desired := config.ResolvedFunction{AWSName: "fn", Alias: "live", MemorySize: memory, Timeout: 30, Runtime: "provided.al2023", Architecture: "arm64", Environment: map[string]string{"TOKEN": "secret"}, Layers: []string{"b", "a"}, VPC: &config.VPCConfig{SubnetIDs: []string{"s2", "s1"}}}
	change, warnings := CompareLambda(desired, nil, LambdaState{Exists: true, MemorySize: 512, Timeout: 30, Runtime: desired.Runtime, Architecture: desired.Architecture, Layers: []string{"a", "b"}, VPC: &config.VPCConfig{SubnetIDs: []string{"s1", "s2"}}, Environment: map[string]string{"TOKEN": "other-secret"}})
	if len(warnings) != 0 || len(change.Diffs) != 2 {
		t.Fatalf("warnings=%v diffs=%v, want only memory and environment", warnings, change.Diffs)
	}
	for _, diff := range change.Diffs {
		if diff.Field == "environment" && diff.Observed.(map[string]string)["TOKEN"] != "<redacted>" {
			t.Fatal("environment value was not redacted")
		}
	}
}
