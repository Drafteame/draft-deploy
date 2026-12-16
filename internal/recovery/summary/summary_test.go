package summary

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func step(kind model.StepKind, fn string, status model.StepStatus, desired, result string) model.Step {
	return model.Step{Kind: kind, Function: fn, Status: status, Desired: desired, Result: result}
}

func TestBuildTriggersApplyCounts(t *testing.T) {
	res := `{"mode":"apply","events":2,"mappings":[{"uuid":"a","source":"sqs","created":true},{"uuid":"b","source":"sqs"}]}`
	s := Build(Input{Service: "live-stats", Stage: "dev", Result: "SUCCEEDED", Steps: []model.Step{
		step(model.StepSyncTriggers, "storelivestats", model.StepConfirmed, `{"mode":"apply"}`, res),
	}})
	if len(s.Functions) != 1 || len(s.Functions[0].Triggers) != 1 {
		t.Fatalf("want one function with one trigger row, got %+v", s.Functions)
	}
	tr := s.Functions[0].Triggers[0]
	if !tr.Known || tr.Created != 1 || tr.Updated != 1 || tr.Mode != "apply" {
		t.Fatalf("triggers = %+v", tr)
	}
	if len(s.Unknown) != 0 {
		t.Fatalf("unknown = %v, want none", s.Unknown)
	}
}

// DEV-1154: a FAILED SYNC_TRIGGERS with an empty result hid the created mappings. It must read as unknown, not as zero.
func TestBuildFailedSyncWithEmptyResultIsUnknown(t *testing.T) {
	s := Build(Input{Service: "live-stats", Stage: "dev", Result: "FAILED", Steps: []model.Step{
		step(model.StepSyncTriggers, "storelivestats", model.StepFailed, `{"mode":"apply"}`, ""),
	}})
	tr := s.Functions[0].Triggers[0]
	if tr.Known {
		t.Fatalf("a FAILED sync with empty result must not be known: %+v", tr)
	}
	if s.Failure == nil || s.Failure.Kind != string(model.StepSyncTriggers) || s.Failure.Function != "storelivestats" {
		t.Fatalf("failure = %+v", s.Failure)
	}
	if len(s.Unknown) != 1 || !strings.Contains(s.Unknown[0], "storelivestats") {
		t.Fatalf("unknown = %v", s.Unknown)
	}
	if !strings.Contains(Markdown(s), "unknown: no record") {
		t.Fatalf("markdown does not show the unknown mappings:\n%s", Markdown(s))
	}
}

func TestBuildUnclosedStepIsUnknown(t *testing.T) {
	s := Build(Input{Service: "s", Stage: "dev", Result: "BLOCKED", Steps: []model.Step{
		step(model.StepUpdateCode, "f", model.StepIntent, "", ""),
	}})
	if len(s.Unknown) != 1 || !strings.Contains(s.Unknown[0], "never closed") {
		t.Fatalf("unknown = %v", s.Unknown)
	}
}

func TestBuildAliasPercentFromDesiredAndVersionFromResult(t *testing.T) {
	s := Build(Input{Service: "s", Stage: "dev", Result: "SUCCEEDED", Steps: []model.Step{
		step(model.StepPublishVersion, "f", model.StepConfirmed, "", `{"version":"7"}`),
		step(model.StepUpdateAlias, "f", model.StepConfirmed, `{"alias":"live","greenPercent":100,"version":"7"}`, `{"aliasRevisionId":"r1"}`),
	}})
	steps := s.Functions[0].Steps
	if steps[0].Version != "7" {
		t.Fatalf("publish version = %q", steps[0].Version)
	}
	if steps[1].Percent != 100 || steps[1].Version != "" {
		t.Fatalf("alias line = %+v", steps[1])
	}
}

func TestBuildFailureFirstFailedStepAndReason(t *testing.T) {
	s := Build(Input{Service: "s", Stage: "dev", Result: "FAILED", FailReason: "x", Steps: []model.Step{
		step(model.StepUpdateCode, "a", model.StepConfirmed, "", `{"codeSha256":"h"}`),
		{Kind: model.StepUpdateAlias, Function: "a", Status: model.StepFailed, FailureCause: "AccessDenied: lambda:UpdateAlias"},
	}})
	if s.Failure == nil || s.Failure.Cause != "AccessDenied: lambda:UpdateAlias" || s.Failure.Function != "a" {
		t.Fatalf("failure = %+v", s.Failure)
	}
	only := Build(Input{Result: "FAILED", FailReason: "owner_check"})
	if only.Failure == nil || only.Failure.Reason != "owner_check" {
		t.Fatalf("reason-only failure = %+v", only.Failure)
	}
}

func TestBuildRemoveStaleCounts(t *testing.T) {
	res := `{"mode":"remove_stale","deletedMappings":2,"deletedRules":1}`
	s := Build(Input{Result: "SUCCEEDED", Steps: []model.Step{
		step(model.StepSyncTriggers, "f", model.StepConfirmed, `{"mode":"remove_stale"}`, res),
	}})
	tr := s.Functions[0].Triggers[0]
	if !tr.Known || tr.Removed != 3 || tr.Mode != "remove_stale" {
		t.Fatalf("triggers = %+v", tr)
	}
}

// A normal deploy writes an apply row and a remove_stale row for the same function. Both must survive: the apply
// counts are not overwritten by the remove_stale row.
// remove_stale that deleted nothing still writes its counts (0), so it is known.
func TestBuildRemoveStaleZeroIsKnown(t *testing.T) {
	s := Build(Input{Result: "SUCCEEDED", Steps: []model.Step{
		step(model.StepSyncTriggers, "f", model.StepConfirmed, `{"mode":"remove_stale"}`, `{"mode":"remove_stale","deletedMappings":0,"deletedRules":0}`),
	}})
	tr := s.Functions[0].Triggers[0]
	if !tr.Known || tr.Removed != 0 || len(s.Unknown) != 0 {
		t.Fatalf("triggers = %+v unknown = %v", tr, s.Unknown)
	}
}

func TestBuildKeepsApplyAndRemoveStaleRowsPerFunction(t *testing.T) {
	apply := `{"mode":"apply","events":1,"mappings":[{"uuid":"a","source":"sqs","created":true}]}`
	remove := `{"mode":"remove_stale","deletedMappings":1,"deletedRules":0}`
	s := Build(Input{Result: "SUCCEEDED", Steps: []model.Step{
		step(model.StepSyncTriggers, "f", model.StepConfirmed, `{"mode":"apply"}`, apply),
		step(model.StepSyncTriggers, "f", model.StepConfirmed, `{"mode":"remove_stale"}`, remove),
	}})
	trs := s.Functions[0].Triggers
	if len(trs) != 2 {
		t.Fatalf("want 2 trigger rows, got %+v", trs)
	}
	if trs[0].Mode != "apply" || trs[0].Created != 1 || !trs[0].Known {
		t.Fatalf("apply row = %+v", trs[0])
	}
	if trs[1].Mode != "remove_stale" || trs[1].Removed != 1 || !trs[1].Known {
		t.Fatalf("remove_stale row = %+v", trs[1])
	}
}

func TestMarkdownAndJSONRoundTrip(t *testing.T) {
	s := Build(Input{Service: "live-stats", Stage: "dev", Result: "SUCCEEDED", OperationID: "op1", Skipped: 2,
		RunURL: "https://example.test/run/1", Steps: []model.Step{step(model.StepUpdateCode, "f", model.StepConfirmed, "", "")}})
	md := Markdown(s)
	for _, want := range []string{"## draft-deploy: live-stats in dev", "**Skipped (disabled for the stage):** 2", "| UPDATE_CODE | CONFIRMED |", "[CI run](https://example.test/run/1)"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "summary.json")
	if err := Write(path, s); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var back Summary
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Schema != Schema || back.SchemaVersion != SchemaVersion || back.Operation != "op1" {
		t.Fatalf("round trip = %+v", back)
	}
	if err := AppendMarkdown(filepath.Join(dir, "step.md"), s); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestBuildGenerationOnlyWhenKnown(t *testing.T) {
	closed := Build(Input{Result: "SUCCEEDED", GenerationFrom: 4, GenerationTo: 5})
	if closed.Generation == nil || closed.Generation.From != 4 || closed.Generation.To != 5 {
		t.Fatalf("generation = %+v", closed.Generation)
	}
	if !strings.Contains(Markdown(closed), "**Generation:** 4 → 5") {
		t.Fatalf("markdown lacks generation:\n%s", Markdown(closed))
	}
	open := Build(Input{Result: "BLOCKED", GenerationFrom: 4})
	if !strings.Contains(Markdown(open), "**Generation:** 4 (not closed)") {
		t.Fatalf("markdown lacks open generation:\n%s", Markdown(open))
	}
	none := Build(Input{Result: "BUSY"})
	if none.Generation != nil {
		t.Fatalf("generation = %+v, want nil when unknown", none.Generation)
	}
}
