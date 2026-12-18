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
		if diff.Field == "environment" && diff.Observed.(map[string]string)["TOKEN"] != "<modified>" {
			t.Fatal("environment change was not identified safely")
		}
	}
}

func TestCompareLambdaLatestUsesPKLAsDesiredState(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "fn", Alias: "live", MemorySize: 1024, Timeout: 30, Runtime: "provided.al2023", Architecture: "arm64", Role: "role"}
	change, differs := CompareLambdaLatest(desired, LambdaState{
		Exists: true,
		Latest: &LambdaVersionState{MemorySize: 1024, Timeout: 30, Runtime: desired.Runtime, Architecture: "arm64", Role: "role"},
		Live:   &LambdaVersionState{MemorySize: 512},
	})
	if differs {
		for _, diff := range change.Diffs {
			if diff.Field == "memorySize" {
				t.Fatalf("$LATEST incorrectly compared with live: %v", change.Diffs)
			}
		}
	}
}

func TestCompareLambdaEnvironmentIdentifiesKeysWithoutValues(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "fn", MemorySize: 1}
	change, _ := CompareLambda(desired, nil, LambdaState{Exists: true, MemorySize: 1, Environment: map[string]string{"REMOVED": "secret"}})
	for _, diff := range change.Diffs {
		if diff.Field != "environment" {
			continue
		}
		observed := diff.Observed.(map[string]string)
		desiredSide := diff.Desired.(map[string]string)
		if observed["REMOVED"] != "<removed>" || desiredSide["REMOVED"] != "<absent>" {
			t.Fatalf("environment keys not identified: observed=%v desired=%v", observed, desiredSide)
		}
		return
	}
	t.Fatal("expected environment diff")
}

func TestCompareLambdaEnvironmentOmitsEqualKeys(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "fn", MemorySize: 1, Environment: map[string]string{"LOG_LEVEL": "info", "TOKEN": "new"}}
	change, _ := CompareLambda(desired, nil, LambdaState{Exists: true, MemorySize: 1, Environment: map[string]string{"LOG_LEVEL": "info", "TOKEN": "old"}})
	for _, diff := range change.Diffs {
		if diff.Field != "environment" {
			continue
		}
		observed := diff.Observed.(map[string]string)
		if _, ok := observed["LOG_LEVEL"]; ok {
			t.Fatalf("unchanged environment key included: %v", observed)
		}
		if observed["TOKEN"] != "<modified>" {
			t.Fatalf("changed environment key missing: %v", observed)
		}
		return
	}
	t.Fatal("expected environment diff")
}

func TestCompareLambdaReportsTracingOnlyWhenTheServiceSetsIt(t *testing.T) {
	base := config.ResolvedFunction{AWSName: "fn", Alias: "live", MemorySize: 128, Timeout: 3, Runtime: "provided.al2023", Architecture: "arm64"}
	observed := LambdaState{Exists: true, MemorySize: 128, Timeout: 3, Runtime: base.Runtime, Architecture: base.Architecture, Tracing: "Active"}
	if change, _ := CompareLambda(base, nil, observed); len(change.Diffs) != 0 {
		t.Fatalf("diffs = %v, want none: tracing is not managed", change.Diffs)
	}
	base.Tracing = "Active"
	if change, _ := CompareLambda(base, nil, observed); len(change.Diffs) != 0 {
		t.Fatalf("diffs = %v, want none: equal", change.Diffs)
	}
	base.Tracing = "PassThrough"
	change, _ := CompareLambda(base, nil, observed)
	if len(change.Diffs) != 1 || change.Diffs[0].Field != "tracing" || change.Diffs[0].Observed != "Active" || change.Diffs[0].Desired != "PassThrough" {
		t.Fatalf("diffs = %v, want a tracing difference Active -> PassThrough", change.Diffs)
	}
}
