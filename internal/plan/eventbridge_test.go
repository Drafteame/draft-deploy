package plan

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"

	"github.com/Drafteame/draft-deploy/internal/config"
)

const (
	testFunction = "usertracking-dev-track-event"
	testAliasARN = "arn:aws:lambda:us-east-2:111122223333:function:usertracking-dev-track-event:live"
	testBusARN   = "arn:aws:events:us-east-2:111122223333:event-bus/user-tracking-dev"
	testRule     = "usertracking-dev-track-event-rule-1"
	testRuleARN  = "arn:aws:events:us-east-2:111122223333:rule/user-tracking-dev/" + testRule
)

func TestCompareEventRulesCreatesRuleTargetAndPermissionWhenNothingExists(t *testing.T) {
	function := config.ResolvedFunction{AWSName: "svc-dev-fn", Alias: "live", Events: []map[string]any{{"schedule": map[string]any{"name": "tick", "rate": "rate(1 minute)"}}}}
	got := CompareEventRules(function, nil, nil)
	if len(got.Warnings) != 0 || len(got.Changes) != 3 {
		t.Fatalf("changes=%v warnings=%v", got.Changes, got.Warnings)
	}
	for _, c := range got.Changes {
		if c.Action != Create {
			t.Fatalf("change %v", c)
		}
	}
	if got.Changes[0].Resource.Name != "svc-dev-fn-schedule-tick" && got.Changes[1].Resource.Name != "svc-dev-fn-schedule-tick" && got.Changes[2].Resource.Name != "svc-dev-fn-schedule-tick" {
		t.Fatalf("changes=%v", got.Changes)
	}
}

func serverlessFunction(extra map[string]any) config.ResolvedFunction {
	cfg := map[string]any{"name": "1", "eventBus": testBusARN, "pattern": map[string]any{"source": []any{"user.tracking"}}}
	for k, v := range extra {
		cfg[k] = v
	}
	return config.ResolvedFunction{AWSName: testFunction, Alias: "live", Events: []map[string]any{{"eventBridge": cfg}}}
}

func serverlessRule(targets ...ObservedTarget) ObservedEventRule {
	r := ObservedEventRule{Name: testRule, ARN: testRuleARN, EventBus: "user-tracking-dev", Pattern: map[string]any{"source": []any{"user.tracking"}}, Targets: targets}
	for _, t := range targets {
		if strings.HasSuffix(t.ARN, ":live") {
			r.TargetARN = t.ARN
		}
	}
	return r
}

func policyFor(sid string, sourceARN string) []byte {
	b, _ := json.Marshal(map[string]any{"Statement": []any{map[string]any{
		"Sid": sid, "Effect": "Allow", "Principal": map[string]any{"Service": "events.amazonaws.com"}, "Action": "lambda:InvokeFunction",
		"Resource": testAliasARN, "Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": sourceARN}},
	}}})
	return b
}

func names(ids []ResourceIdentity) string {
	var parts []string
	for _, id := range ids {
		parts = append(parts, id.Type+"|"+id.Name)
	}
	return strings.Join(parts, "\n")
}

func TestAdoptedServerlessRuleShowsNoCreationNorDeletion(t *testing.T) {
	function := serverlessFunction(map[string]any{"ruleName": testRule})
	observed := []ObservedEventRule{serverlessRule(ObservedTarget{ID: testRule + "-target", ARN: testAliasARN})}
	got := CompareEventRules(function, observed, policyFor("usertracking-dev-TrackDasheventEventBridgeLambdaPermission1-XhiDeV4M5LEy", testRuleARN))
	if len(got.Changes) != 0 || len(got.Warnings) != 0 {
		t.Fatalf("changes=%v warnings=%v, want none (the bus is given as an ARN and read as a name)", got.Changes, got.Warnings)
	}
	want := []string{
		"EventBridge rule|" + testRule,
		"EventBridge target|" + testRule + " -> " + testFunction + ":live",
		"Lambda permission (EventBridge)|" + testFunction + ":live <- " + testRule,
	}
	if got := strings.Split(names(got.Unchanged), "\n"); len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("unchanged = %v, want %v", got, want)
	}
}

func TestPlanWithoutRuleNameStillProposesTheRenameAndWarnsAboutTheServerlessRule(t *testing.T) {
	function := serverlessFunction(nil)
	observed := []ObservedEventRule{serverlessRule(ObservedTarget{ID: "t", ARN: testAliasARN})}
	got := CompareEventRules(function, observed, policyFor("sls-sid", testRuleARN))
	creates := 0
	for _, c := range got.Changes {
		if c.Action == Delete {
			t.Fatalf("a Serverless rule is never proposed for deletion: %v", c)
		}
		if c.Action == Create {
			creates++
		}
	}
	if creates != 3 {
		t.Fatalf("changes = %v, want the rule, target and permission of %s-eb-1 created", got.Changes, testFunction)
	}
	if len(got.Warnings) != 1 || got.Warnings[0].Code != "event-rule-unmanaged" {
		t.Fatalf("warnings = %v", got.Warnings)
	}
}

func TestSecondTargetOfTheSameFunctionIsADeleteAndAMissingAliasTargetACreate(t *testing.T) {
	function := serverlessFunction(map[string]any{"ruleName": testRule})
	unqualified := "arn:aws:lambda:us-east-2:111122223333:function:" + testFunction
	got := CompareEventRules(function, []ObservedEventRule{serverlessRule(ObservedTarget{ID: "a", ARN: testAliasARN}, ObservedTarget{ID: "b", ARN: unqualified})}, policyFor("x", testRuleARN))
	if len(got.Changes) != 1 || got.Changes[0].Action != Delete || got.Changes[0].Resource.Type != "EventBridge target" {
		t.Fatalf("changes = %v, want one target DELETE", got.Changes)
	}
	got = CompareEventRules(function, []ObservedEventRule{serverlessRule(ObservedTarget{ID: "b", ARN: unqualified})}, policyFor("x", testRuleARN))
	var kinds []string
	for _, c := range got.Changes {
		kinds = append(kinds, string(c.Action)+" "+c.Resource.Type)
	}
	sort.Strings(kinds)
	if strings.Join(kinds, ",") != "CREATE EventBridge target,DELETE EventBridge target,UPDATE EventBridge rule" {
		t.Fatalf("changes = %v", kinds)
	}
}

func TestMissingPermissionIsACreate(t *testing.T) {
	function := serverlessFunction(map[string]any{"ruleName": testRule})
	got := CompareEventRules(function, []ObservedEventRule{serverlessRule(ObservedTarget{ID: "a", ARN: testAliasARN})}, policyFor("x", testRuleARN+"-other"))
	if len(got.Changes) != 1 || got.Changes[0].Action != Create || got.Changes[0].Resource.Type != "Lambda permission (EventBridge)" {
		t.Fatalf("changes = %v", got.Changes)
	}
}

func TestStaleRuleDeploySetUpIsADeleteWithTargetAndPermissionButServerlessOnesAreNot(t *testing.T) {
	function := config.ResolvedFunction{AWSName: "svc-dev-fn", Alias: "live"}
	function.Events = []map[string]any{{"schedule": map[string]any{"name": "keep", "rate": "rate(1 hour)"}}}
	keepARN := "arn:aws:events:us-east-2:1:rule/svc-dev-fn-schedule-keep"
	oldARN := "arn:aws:events:us-east-2:1:rule/svc-dev-fn-eb-old"
	slsARN := "arn:aws:events:us-east-2:1:rule/svc-dev-fn-rule-1"
	alias := "arn:aws:lambda:us-east-2:1:function:svc-dev-fn:live"
	policy, _ := json.Marshal(map[string]any{"Statement": []any{
		map[string]any{"Sid": "eb-svc-dev-fn-schedule-keep", "Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": keepARN}}},
		map[string]any{"Sid": "eb-svc-dev-fn-eb-old", "Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": oldARN}}},
		map[string]any{"Sid": "sls-sid", "Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": slsARN}}},
	}})
	observed := []ObservedEventRule{
		{Name: "svc-dev-fn-schedule-keep", ARN: keepARN, Schedule: "rate(1 hour)", TargetARN: alias, Targets: []ObservedTarget{{ID: "svc-dev-fn-schedule-keep-target", ARN: alias}}},
		{Name: "svc-dev-fn-eb-old", ARN: oldARN, TargetARN: alias, Targets: []ObservedTarget{{ID: "svc-dev-fn-eb-old-target", ARN: alias}}},
		{Name: "svc-dev-fn-rule-1", ARN: slsARN, TargetARN: alias, Targets: []ObservedTarget{{ID: "sls", ARN: alias}}},
	}
	got := CompareEventRules(function, observed, policy)
	var deletes []string
	for _, c := range got.Changes {
		if c.Action != Delete {
			t.Fatalf("unexpected change %v", c)
		}
		deletes = append(deletes, c.Resource.Type)
	}
	if strings.Join(deletes, ",") != "EventBridge rule,EventBridge target,Lambda permission (EventBridge)" || !strings.Contains(got.Changes[0].Resource.Name, "eb-old") {
		t.Fatalf("changes = %v", got.Changes)
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0].Message, "svc-dev-fn-rule-1") {
		t.Fatalf("warnings = %v", got.Warnings)
	}
}

func TestUnchangedIsPrintedAndDoesNotCountAsAChange(t *testing.T) {
	result := Result{Header: Header{Service: "s"}, Unchanged: []ResourceIdentity{{Type: "EventBridge target", Name: "r -> f:live"}}}
	if result.HasChanges() {
		t.Fatal("unchanged resources are not changes")
	}
	var human bytes.Buffer
	if err := WriteHuman(&human, result); err != nil || !strings.Contains(human.String(), "UNCHANGED EventBridge target r -> f:live") {
		t.Fatalf("%v %q", err, human.String())
	}
	var js bytes.Buffer
	if err := WriteJSON(&js, result); err != nil || !strings.Contains(js.String(), `"unchanged"`) {
		t.Fatalf("%v %q", err, js.String())
	}
	var without bytes.Buffer
	_ = WriteJSON(&without, Result{})
	if strings.Contains(without.String(), "unchanged") {
		t.Fatalf("the field must be omitted when empty: %s", without.String())
	}
}

type fakeReader struct {
	rules   map[string]*eventbridge.DescribeRuleOutput // by bus|name
	targets map[string][]ebtypes.Target
	listed  []ebtypes.Rule
}

func (f *fakeReader) ListRules(context.Context, *eventbridge.ListRulesInput, ...func(*eventbridge.Options)) (*eventbridge.ListRulesOutput, error) {
	return &eventbridge.ListRulesOutput{Rules: f.listed}, nil
}

func (f *fakeReader) DescribeRule(_ context.Context, in *eventbridge.DescribeRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error) {
	r, ok := f.rules[aws.ToString(in.Name)]
	if !ok {
		return nil, &ebtypes.ResourceNotFoundException{}
	}
	return r, nil
}

func (f *fakeReader) ListTargetsByRule(_ context.Context, in *eventbridge.ListTargetsByRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error) {
	return &eventbridge.ListTargetsByRuleOutput{Targets: f.targets[aws.ToString(in.Rule)]}, nil
}

func TestReadEventRulesFindsAnExplicitRuleByNameEvenWithAnotherPrefix(t *testing.T) {
	function := serverlessFunction(map[string]any{"ruleName": "legacy-name-1"})
	reader := LambdaReader{EventBridge: &fakeReader{
		rules:   map[string]*eventbridge.DescribeRuleOutput{"legacy-name-1": {Name: aws.String("legacy-name-1"), Arn: aws.String(testRuleARN), EventBusName: aws.String("user-tracking-dev"), EventPattern: aws.String(`{"source":["user.tracking"]}`)}},
		targets: map[string][]ebtypes.Target{"legacy-name-1": {{Id: aws.String("t1"), Arn: aws.String(testAliasARN)}}},
	}}
	rules, err := reader.ReadEventRules(t.Context(), function)
	if err != nil || len(rules) != 1 || rules[0].Name != "legacy-name-1" || rules[0].TargetARN != testAliasARN || rules[0].EventBus != "user-tracking-dev" {
		t.Fatalf("rules=%+v err=%v", rules, err)
	}
	got := CompareEventRules(function, rules, policyFor("x", testRuleARN))
	if len(got.Changes) != 0 {
		t.Fatalf("changes = %v", got.Changes)
	}
}

func TestReadEventRulesListsOtherRulesOfTheFunctionAliasOnly(t *testing.T) {
	function := config.ResolvedFunction{AWSName: "svc-dev-fn", Alias: "live"}
	reader := LambdaReader{EventBridge: &fakeReader{
		listed: []ebtypes.Rule{{Name: aws.String("svc-dev-fn-eb-a"), Arn: aws.String("arn:a")}, {Name: aws.String("svc-dev-fn-eb-b"), Arn: aws.String("arn:b")}},
		targets: map[string][]ebtypes.Target{
			"svc-dev-fn-eb-a": {{Id: aws.String("t"), Arn: aws.String("arn:aws:lambda:us-east-2:1:function:svc-dev-fn:live")}},
			"svc-dev-fn-eb-b": {{Id: aws.String("t"), Arn: aws.String("arn:aws:lambda:us-east-2:1:function:other:live")}},
		},
	}}
	rules, err := reader.ReadEventRules(t.Context(), function)
	if err != nil || len(rules) != 1 || rules[0].Name != "svc-dev-fn-eb-a" {
		t.Fatalf("rules=%+v err=%v", rules, err)
	}
}

func TestCompareEventRulesReportsTheStateOnlyWhenTheEventSetsOne(t *testing.T) {
	target := ObservedTarget{ID: "t", ARN: testAliasARN}
	disabled := serverlessRule(target)
	disabled.State = string(ebtypes.RuleStateDisabled)
	policy := policyFor("eb-"+testRule, testRuleARN)

	for _, c := range CompareEventRules(serverlessFunction(map[string]any{"ruleName": testRule}), []ObservedEventRule{disabled}, policy).Changes {
		if c.Action == Update {
			t.Fatalf("no explicit state: %v", c)
		}
	}

	got := CompareEventRules(serverlessFunction(map[string]any{"ruleName": testRule, "enabled": true}), []ObservedEventRule{disabled}, policy)
	found := false
	for _, c := range got.Changes {
		if c.Action == Update && c.Resource.Name == testRule && len(c.Diffs) == 1 && c.Diffs[0].Field == "state" && c.Diffs[0].Desired == "ENABLED" {
			found = true
		}
	}
	if !found {
		t.Fatalf("changes=%v, want a state update", got.Changes)
	}
}
