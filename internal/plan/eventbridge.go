package plan

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type EventRule struct {
	Name      string
	EventBus  string
	Pattern   any
	Schedule  string
	Input     any
	TargetARN string
}

type ObservedEventRule struct {
	Name      string
	EventBus  string
	Pattern   any
	Schedule  string
	Input     any
	TargetARN string
}

func DesiredEventRules(function config.ResolvedFunction) []EventRule {
	var result []EventRule
	for _, raw := range function.Events {
		for kind, value := range raw {
			data, _ := json.Marshal(value)
			if kind == "eventBridge" {
				var v struct {
					Name     string `json:"name"`
					EventBus string `json:"eventBus"`
					Pattern  any    `json:"pattern"`
				}
				if json.Unmarshal(data, &v) == nil {
					result = append(result, EventRule{Name: function.AWSName + "-eb-" + v.Name, EventBus: v.EventBus, Pattern: v.Pattern, TargetARN: functionAliasARN(function)})
				}
			}
			if kind == "schedule" {
				var v struct {
					Name  string `json:"name"`
					Rate  string `json:"rate"`
					Input any    `json:"input"`
				}
				if json.Unmarshal(data, &v) == nil {
					result = append(result, EventRule{Name: function.AWSName + "-schedule-" + v.Name, Schedule: v.Rate, Input: v.Input, TargetARN: functionAliasARN(function)})
				}
			}
		}
	}
	return result
}

func CompareEventRules(function config.ResolvedFunction, observed []ObservedEventRule) ([]Change, []Warning) {
	desired := DesiredEventRules(function)
	byName := map[string]ObservedEventRule{}
	for _, rule := range observed {
		byName[rule.Name] = rule
	}
	var changes []Change
	for _, want := range desired {
		id := ResourceIdentity{Type: "EventBridge rule", Name: want.Name}
		got, ok := byName[want.Name]
		if !ok {
			changes = append(changes, Change{Resource: id, Action: Create})
			continue
		}
		delete(byName, want.Name)
		var diffs []Difference
		add := func(field string, a, b any) {
			if !reflect.DeepEqual(a, b) {
				diffs = append(diffs, Difference{Field: field, Observed: a, Desired: b})
			}
		}
		add("eventBus", got.EventBus, want.EventBus)
		add("pattern", normalJSON(got.Pattern), normalJSON(want.Pattern))
		add("schedule", got.Schedule, want.Schedule)
		add("input", normalJSON(got.Input), normalJSON(want.Input))
		if !sameTarget(got.TargetARN, want.TargetARN) {
			add("target", got.TargetARN, want.TargetARN)
		}
		if len(diffs) > 0 {
			changes = append(changes, Change{Resource: id, Action: Update, Diffs: diffs})
		}
	}
	// Remaining rules were read through the service's stable naming and are safe to remove.
	for name := range byName {
		changes = append(changes, Change{Resource: ResourceIdentity{Type: "EventBridge rule", Name: name}, Action: Delete})
	}
	sort.Slice(changes, func(i, j int) bool { return resourceKey(changes[i].Resource) < resourceKey(changes[j].Resource) })
	return changes, nil
}

func functionAliasARN(function config.ResolvedFunction) string {
	return function.AWSName + ":" + function.Alias
}
func sameTarget(observed, desired string) bool {
	return observed == desired || strings.HasSuffix(observed, ":function:"+desired) || strings.HasSuffix(observed, ":"+desired)
}
