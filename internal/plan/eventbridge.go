package plan

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/pkg/eventrule"
)

const (
	typeRule       = "EventBridge rule"
	typeTarget     = "EventBridge target"
	typePermission = "Lambda permission (EventBridge)"
)

type EventRule struct {
	Name      string
	EventBus  string
	Pattern   any
	Schedule  string
	Input     any
	TargetARN string
	// Enabled is the state the event asks for; nil when any state is right.
	Enabled *bool
}

// ObservedTarget is one target of an observed rule.
type ObservedTarget struct {
	ID  string
	ARN string
}

type ObservedEventRule struct {
	Name      string
	ARN       string
	EventBus  string
	Pattern   any
	Schedule  string
	Input     any
	TargetARN string
	Targets   []ObservedTarget
	State     string
}

// DesiredEventRules is the rule of every eventBridge and schedule event of the
// function: its explicit ruleName, else the name draft-deploy builds.
func DesiredEventRules(function config.ResolvedFunction) []EventRule {
	var result []EventRule
	for _, raw := range function.Events {
		for kind, value := range raw {
			data, _ := json.Marshal(value)
			if kind == "eventBridge" {
				var v struct {
					Name     string `json:"name"`
					RuleName string `json:"ruleName"`
					EventBus string `json:"eventBus"`
					Pattern  any    `json:"pattern"`
					Enabled  *bool  `json:"enabled"`
				}
				if json.Unmarshal(data, &v) == nil {
					result = append(result, EventRule{Name: eventrule.EventBridgeName(function.AWSName, v.Name, v.RuleName), EventBus: v.EventBus, Pattern: v.Pattern, TargetARN: functionAliasARN(function), Enabled: v.Enabled})
				}
			}
			if kind == "schedule" {
				var v struct {
					Name     string `json:"name"`
					RuleName string `json:"ruleName"`
					Rate     string `json:"rate"`
					Input    any    `json:"input"`
					Enabled  *bool  `json:"enabled"`
				}
				if json.Unmarshal(data, &v) == nil {
					result = append(result, EventRule{Name: eventrule.ScheduleName(function.AWSName, v.Name, v.RuleName), Schedule: v.Rate, Input: v.Input, TargetARN: functionAliasARN(function), Enabled: v.Enabled})
				}
			}
		}
	}
	return result
}

// EventRuleComparison is what the plan says about the rules, targets and
// invoke permissions of one function. Unchanged lists what already is as the
// config asks, so "no creation and no deletion" can be read in the output.
type EventRuleComparison struct {
	Changes   []Change
	Warnings  []Warning
	Unchanged []ResourceIdentity
}

// CompareEventRules compares the rules of the function, their targets and the
// invoke permissions in policy (the JSON of the alias policy, nil when unread).
//
// The same adoption rules as the deploy apply: a declared rule is the one with
// its explicit ruleName or built name; the target that already points at the
// alias is kept (a Serverless rule's own id), a second target of the same function
// is a DELETE; a statement that already lets the rule invoke the alias is kept
// whatever its Sid. A rule that is observed but not declared is only a DELETE when
// draft-deploy created it (an "eb-" statement and a built name); any other is
// reported as a warning and left alone, exactly like the deploy.
func CompareEventRules(function config.ResolvedFunction, observed []ObservedEventRule, policy []byte) EventRuleComparison {
	desired := DesiredEventRules(function)
	alias := function.Alias
	var statements []eventrule.Statement
	if len(policy) > 0 {
		statements, _ = eventrule.ParsePolicy(string(policy))
	}
	byName := map[string]ObservedEventRule{}
	for _, rule := range observed {
		byName[rule.Name] = rule
	}
	var out EventRuleComparison
	permission := func(rule string) ResourceIdentity {
		return ResourceIdentity{Type: typePermission, Name: function.AWSName + ":" + alias + " <- " + rule}
	}
	hasStatement := func(rule, ruleARN string) bool {
		for _, st := range statements {
			if st.Sid == eventrule.StatementPrefix+rule || st.AllowsRule(function.AWSName, alias, ruleARN) {
				return true
			}
		}
		return false
	}
	targetID := func(rule string) ResourceIdentity {
		return ResourceIdentity{Type: typeTarget, Name: rule + " -> " + function.AWSName + ":" + alias}
	}
	for _, want := range desired {
		id := ResourceIdentity{Type: typeRule, Name: want.Name}
		got, ok := byName[want.Name]
		if !ok {
			out.Changes = append(out.Changes, Change{Resource: id, Action: Create}, Change{Resource: targetID(want.Name), Action: Create}, Change{Resource: permission(want.Name), Action: Create})
			continue
		}
		delete(byName, want.Name)
		var diffs []Difference
		add := func(field string, a, b any) {
			if !reflect.DeepEqual(a, b) {
				diffs = append(diffs, Difference{Field: field, Observed: a, Desired: b})
			}
		}
		add("eventBus", eventrule.BusName(got.EventBus), eventrule.BusName(want.EventBus))
		add("pattern", normalJSON(got.Pattern), normalJSON(want.Pattern))
		add("schedule", got.Schedule, want.Schedule)
		add("input", normalJSON(got.Input), normalJSON(want.Input))
		if want.Enabled != nil {
			add("state", got.State, string(eventrule.RuleState(*want.Enabled)))
		}
		if !sameTarget(got.TargetARN, want.TargetARN) {
			add("target", got.TargetARN, want.TargetARN)
		}
		if len(diffs) > 0 {
			out.Changes = append(out.Changes, Change{Resource: id, Action: Update, Diffs: diffs})
		} else {
			out.Unchanged = append(out.Unchanged, id)
		}
		keepID, remove := eventrule.PlanTargets(observedTargets(got), want.Name, function.AWSName, alias)
		hasAlias := false
		for _, t := range got.Targets {
			if eventrule.PointsAtAlias(t.ARN, function.AWSName, alias) && t.ID == keepID {
				hasAlias = true
			}
		}
		if hasAlias {
			out.Unchanged = append(out.Unchanged, targetID(want.Name))
		} else {
			out.Changes = append(out.Changes, Change{Resource: targetID(want.Name), Action: Create})
		}
		for _, id := range remove {
			arn := ""
			for _, t := range got.Targets {
				if t.ID == id {
					arn = t.ARN
				}
			}
			out.Changes = append(out.Changes, Change{Resource: ResourceIdentity{Type: typeTarget, Name: want.Name + " -> " + shortTarget(arn)}, Action: Delete})
		}
		if hasStatement(want.Name, got.ARN) {
			out.Unchanged = append(out.Unchanged, permission(want.Name))
		} else {
			out.Changes = append(out.Changes, Change{Resource: permission(want.Name), Action: Create})
		}
	}
	// Observed rules that are not declared. The deploy only deletes the ones it created.
	for name, got := range byName {
		owned := false
		for _, st := range statements {
			if st.Sid == eventrule.StatementPrefix+name {
				owned = true
			}
		}
		if owned && eventrule.BuiltByDeploy(function.AWSName, name) {
			out.Changes = append(out.Changes, Change{Resource: ResourceIdentity{Type: typeRule, Name: name}, Action: Delete})
			for _, t := range got.Targets {
				out.Changes = append(out.Changes, Change{Resource: ResourceIdentity{Type: typeTarget, Name: name + " -> " + shortTarget(t.ARN)}, Action: Delete})
			}
			out.Changes = append(out.Changes, Change{Resource: permission(name), Action: Delete})
			continue
		}
		rid := ResourceIdentity{Type: typeRule, Name: name}
		out.Warnings = append(out.Warnings, Warning{Resource: &rid, Code: "event-rule-unmanaged", Message: fmt.Sprintf("rule %s sends events to %s:%s but is not declared and was not created by draft-deploy: it is left in place and keeps delivering", name, function.AWSName, alias)})
	}
	sort.Slice(out.Changes, func(i, j int) bool {
		return resourceKey(out.Changes[i].Resource) < resourceKey(out.Changes[j].Resource)
	})
	sort.Slice(out.Unchanged, func(i, j int) bool { return resourceKey(out.Unchanged[i]) < resourceKey(out.Unchanged[j]) })
	return out
}

func observedTargets(rule ObservedEventRule) []eventrule.Target {
	out := make([]eventrule.Target, 0, len(rule.Targets))
	for _, t := range rule.Targets {
		out = append(out, eventrule.Target{ID: t.ID, ARN: t.ARN})
	}
	return out
}

// shortTarget is the part of a target ARN after ":function:" (or the ARN).
func shortTarget(arn string) string {
	if _, rest, ok := strings.Cut(arn, ":function:"); ok {
		return rest
	}
	return arn
}

func functionAliasARN(function config.ResolvedFunction) string {
	return function.AWSName + ":" + function.Alias
}
func sameTarget(observed, desired string) bool {
	return observed == desired || strings.HasSuffix(observed, ":function:"+desired) || strings.HasSuffix(observed, ":"+desired)
}

// CheckServerlessSchedules is the guard that plan and deploy share: it refuses a service
// whose functions still have live schedule rules created by Serverless that no schedule
// event declares with its ruleName (see eventrule.CheckUndeclaredServerlessSchedules).
func CheckServerlessSchedules(ctx context.Context, api eventrule.RuleAPI, svc *config.ServiceConfig, keys []string) error {
	fns := make([]eventrule.ServerlessScheduleFunction, 0, len(keys))
	for _, key := range keys {
		function, err := svc.ResolveFunction(key)
		if err != nil {
			return err
		}
		declared := map[string]bool{}
		for _, rule := range DesiredEventRules(function) {
			if rule.Schedule != "" {
				declared[rule.Name] = true
			}
		}
		fns = append(fns, eventrule.ServerlessScheduleFunction{Key: key, AWSName: function.AWSName, Declared: declared})
	}
	return eventrule.CheckUndeclaredServerlessSchedules(ctx, api, svc.Name, svc.Stage, fns)
}
