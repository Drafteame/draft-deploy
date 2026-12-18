package plan

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

func TestCompareEventMappings(t *testing.T) {
	batch := 20
	desired := config.ResolvedFunction{AWSName: "fn", Events: []map[string]any{{"sqs": map[string]any{"arn": "queue", "batchSize": 20, "maximumConcurrency": batch}}}}
	changes, warnings := CompareEventMappings(desired, []EventMapping{{SourceARN: "queue", BatchSize: 10}})
	if len(warnings) != 0 || len(changes) != 1 || changes[0].Action != Update {
		t.Fatalf("changes=%v warnings=%v", changes, warnings)
	}
	if changes[0].Diffs[0].Field != "batchSize" {
		t.Fatalf("diff=%v", changes[0].Diffs)
	}
}

func TestCompareEventMappingsContinuesAfterUnsupportedEvent(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "fn", Events: []map[string]any{
		{"eventBridge": map[string]any{}},
		{"unsupported": map[string]any{}},
		{"sqs": map[string]any{"arn": "queue", "batchSize": 20}},
	}}
	changes, warnings := CompareEventMappings(desired, []EventMapping{{SourceARN: "queue", BatchSize: 10}})
	if len(changes) != 1 || changes[0].Action != Update || len(warnings) != 1 {
		t.Fatalf("changes=%v warnings=%v, want mapping diff and only unsupported warning", changes, warnings)
	}
	if warnings[0].Message == "event type \"eventBridge\" is not supported by the current reader" {
		t.Fatal("eventBridge should be handled by its dedicated comparator")
	}
}

func TestCompareEventMappingsReportsTheStateOnlyWhenTheEventSetsOne(t *testing.T) {
	enabled, disabled := true, false
	observed := []EventMapping{{SourceARN: "queue", BatchSize: 10, Enabled: &enabled}}

	unset := config.ResolvedFunction{AWSName: "fn", Events: []map[string]any{{"sqs": map[string]any{"arn": "queue"}}}}
	if changes, _ := CompareEventMappings(unset, []EventMapping{{SourceARN: "queue", BatchSize: 10, Enabled: &disabled}}); len(changes) != 0 {
		t.Fatalf("no explicit state: changes=%v", changes)
	}

	off := config.ResolvedFunction{AWSName: "fn", Events: []map[string]any{{"sqs": map[string]any{"arn": "queue", "enabled": false}}}}
	changes, _ := CompareEventMappings(off, observed)
	if len(changes) != 1 || len(changes[0].Diffs) != 1 || changes[0].Diffs[0].Field != "enabled" || changes[0].Diffs[0].Desired != false {
		t.Fatalf("changes=%v", changes)
	}

	on := config.ResolvedFunction{AWSName: "fn", Events: []map[string]any{{"sqs": map[string]any{"arn": "queue", "enabled": true}}}}
	if changes, _ := CompareEventMappings(on, observed); len(changes) != 0 {
		t.Fatalf("already enabled: changes=%v", changes)
	}
}
