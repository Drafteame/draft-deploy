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

// DEV-1366: the deploy keeps the deployed release metadata of a function whose code did not change, and plan cannot see
// the code, so a difference only in those variables is not a change, on the published version and on $LATEST.
func TestCompareLambdaIgnoresReleaseMetadataDifferences(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "fn", Alias: "live", MemorySize: 128, Timeout: 30, Runtime: "provided.al2023", Architecture: "arm64", Role: "role",
		Environment: map[string]string{"APP_VERSION": "new", "DD_VERSION": "new", "DD_GIT_COMMIT_SHA": "new", "LOG_LEVEL": "info"}}
	old := map[string]string{"APP_VERSION": "old", "DD_VERSION": "old", "DD_GIT_COMMIT_SHA": "old", "LOG_LEVEL": "info"}
	version := &LambdaVersionState{MemorySize: 128, Timeout: 30, Runtime: desired.Runtime, Architecture: "arm64", Role: "role", Environment: old}
	observed := LambdaState{Exists: true, MemorySize: 128, Timeout: 30, Runtime: desired.Runtime, Architecture: "arm64", Role: "role", Environment: old, Live: version, Latest: version}

	change, _ := CompareLambda(desired, nil, observed)
	if len(change.Diffs) != 0 {
		t.Fatalf("a difference only in the release metadata is reported for the published version: %+v", change.Diffs)
	}
	if latest, differs := CompareLambdaLatest(desired, observed); differs {
		t.Fatalf("a difference only in the release metadata is reported for $LATEST: %+v", latest)
	}
}

// Any other environment variable still differs, and the report does not mention the metadata variables.
func TestCompareLambdaStillReportsOtherEnvironmentDifferencesWithReleaseMetadata(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "fn", MemorySize: 1, Environment: map[string]string{"APP_VERSION": "new", "TOKEN": "a"}}
	observed := LambdaState{Exists: true, MemorySize: 1, Environment: map[string]string{"APP_VERSION": "old", "TOKEN": "b"}}

	change, _ := CompareLambda(desired, nil, observed)

	if len(change.Diffs) != 1 || change.Diffs[0].Field != "environment" {
		t.Fatalf("diffs %+v, want one environment difference", change.Diffs)
	}
	for _, side := range []any{change.Diffs[0].Observed, change.Diffs[0].Desired} {
		if env, ok := side.(map[string]string); !ok || len(env) != 1 || env["TOKEN"] == "" {
			t.Fatalf("environment report %v, want only TOKEN", side)
		}
	}
}

// A metadata variable that exists on one side only is still a difference: the function would change.
func TestCompareLambdaReportsReleaseMetadataMissingOnOneSide(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "fn", MemorySize: 1, Environment: map[string]string{"APP_VERSION": "new"}}
	observed := LambdaState{Exists: true, MemorySize: 1, Environment: map[string]string{}}

	change, _ := CompareLambda(desired, nil, observed)

	if len(change.Diffs) != 1 || change.Diffs[0].Field != "environment" {
		t.Fatalf("diffs %+v, want the missing variable reported", change.Diffs)
	}
}
