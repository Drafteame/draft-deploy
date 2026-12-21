package plan

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type EventMapping struct {
	SourceARN          string
	BatchSize          int
	BatchWindow        int
	ResponseTypes      []string
	MaximumConcurrency *int
	// Enabled is the state the event asks for (nil: any state is right) or, read from AWS, the state the mapping has.
	Enabled *bool
}

// CompareEventMappings compares only SQS/Kinesis mappings, whose ownership is
// proven by reading mappings qualified to this function alias.
func CompareEventMappings(function config.ResolvedFunction, observed []EventMapping) ([]Change, []Warning) {
	return compareEventMappings(function, observed, "")
}

// CompareEventMappingsMovingTo compares mappings read from the unqualified function while the alias does not exist yet.
// A mapping of a desired source that is attached to the unqualified function is not created: the deploy moves it to
// alias (a "function" difference), so it is reported as an update even when its settings already match.
func CompareEventMappingsMovingTo(function config.ResolvedFunction, observed []EventMapping, alias string) ([]Change, []Warning) {
	return compareEventMappings(function, observed, alias)
}

func compareEventMappings(function config.ResolvedFunction, observed []EventMapping, movingTo string) ([]Change, []Warning) {
	warnings := []Warning{}
	desired := []EventMapping{}
	for _, raw := range function.Events {
		for kind, value := range raw {
			if kind == "http" || kind == "httpApi" || kind == "eventBridge" || kind == "schedule" {
				continue
			}
			if kind != "sqs" && kind != "kinesis" {
				id := ResourceIdentity{Type: "Lambda", Name: function.AWSName}
				warnings = append(warnings, Warning{Resource: &id, Code: "event-unverified", Message: fmt.Sprintf("event type %q is not supported by the current reader", kind)})
				continue
			}
			data, err := json.Marshal(value)
			if err != nil {
				continue
			}
			var v struct {
				ARN                   string `json:"arn"`
				BatchSize             int    `json:"batchSize"`
				MaximumBatchingWindow *int   `json:"maximumBatchingWindow"`
				FunctionResponseType  string `json:"functionResponseType"`
				MaximumConcurrency    *int   `json:"maximumConcurrency"`
				Enabled               *bool  `json:"enabled"`
			}
			if json.Unmarshal(data, &v) != nil || v.ARN == "" {
				continue
			}
			batch := v.BatchSize
			if batch == 0 {
				if kind == "sqs" {
					batch = 10
				} else {
					batch = 100
				}
			}
			mapping := EventMapping{SourceARN: v.ARN, BatchSize: batch, MaximumConcurrency: v.MaximumConcurrency, Enabled: v.Enabled}
			if v.MaximumBatchingWindow != nil {
				mapping.BatchWindow = *v.MaximumBatchingWindow
			}
			if v.FunctionResponseType != "" {
				mapping.ResponseTypes = []string{v.FunctionResponseType}
			}
			desired = append(desired, mapping)
		}
	}
	byARN := map[string]EventMapping{}
	for _, mapping := range observed {
		byARN[mapping.SourceARN] = mapping
	}
	changes := []Change{}
	for _, want := range desired {
		resource := ResourceIdentity{Type: "Lambda event source mapping", Name: function.AWSName + " <- " + want.SourceARN}
		got, ok := byARN[want.SourceARN]
		if !ok {
			changes = append(changes, Change{Resource: resource, Action: Create})
			continue
		}
		delete(byARN, want.SourceARN)
		diffs := eventDiff(got, want)
		if movingTo != "" {
			diffs = append([]Difference{{Field: "function", Observed: function.AWSName, Desired: movingTo}}, diffs...)
		}
		if len(diffs) > 0 {
			changes = append(changes, Change{Resource: resource, Action: Update, Diffs: diffs})
		}
	}
	for arn := range byARN {
		changes = append(changes, Change{Resource: ResourceIdentity{Type: "Lambda event source mapping", Name: function.AWSName + " <- " + arn}, Action: Delete})
	}
	sort.Slice(changes, func(i, j int) bool { return resourceKey(changes[i].Resource) < resourceKey(changes[j].Resource) })
	return changes, warnings
}

func eventDiff(got, want EventMapping) []Difference {
	diffs := []Difference{}
	add := func(field string, a, b any) {
		if !reflect.DeepEqual(a, b) {
			diffs = append(diffs, Difference{Field: field, Observed: a, Desired: b})
		}
	}
	add("batchSize", got.BatchSize, want.BatchSize)
	add("maximumBatchingWindow", got.BatchWindow, want.BatchWindow)
	add("functionResponseTypes", got.ResponseTypes, want.ResponseTypes)
	add("maximumConcurrency", intPtrValue(got.MaximumConcurrency), intPtrValue(want.MaximumConcurrency))
	if want.Enabled != nil {
		add("enabled", boolPtrValue(got.Enabled), *want.Enabled)
	}
	return diffs
}

func boolPtrValue(v *bool) any {
	if v == nil {
		return nil
	}
	return *v
}

func intPtrValue(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

// DuplicateEventMappingWarnings warns about an Enabled mapping left on the unqualified function for a source the alias already
// consumes: two consumers of one queue. The deploy disables it (never deletes it).
func DuplicateEventMappingWarnings(function config.ResolvedFunction, onAlias, onUnqualified []EventMapping) []Warning {
	have := map[string]bool{}
	for _, m := range onAlias {
		have[m.SourceARN] = true
	}
	warnings := []Warning{}
	for _, m := range onUnqualified {
		if !have[m.SourceARN] {
			continue
		}
		id := ResourceIdentity{Type: "Lambda event source mapping", Name: function.AWSName + " <- " + m.SourceARN}
		warnings = append(warnings, Warning{Resource: &id, Code: "event-mapping-duplicate", Message: "an Enabled mapping of this source is attached to the unqualified function next to the alias mapping (two consumers of one source); the deploy disables it, never deletes it"})
	}
	return warnings
}
