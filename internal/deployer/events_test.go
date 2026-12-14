package deployer

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
)

const (
	testFn       = "usertracking-dev-track-event"
	testAlias    = "live"
	testAliasARN = "arn:aws:lambda:us-east-2:111122223333:function:usertracking-dev-track-event:live"
	testBus      = "arn:aws:events:us-east-2:111122223333:event-bus/user-tracking-dev"
	slsRule      = "usertracking-dev-track-event-rule-1"
)

func ruleARN(bus, rule string) string {
	b := strings.TrimPrefix(bus, "arn:aws:events:us-east-2:111122223333:event-bus/")
	if b == "" || b == "default" {
		return "arn:aws:events:us-east-2:111122223333:rule/" + rule
	}
	return "arn:aws:events:us-east-2:111122223333:rule/" + b + "/" + rule
}

type fakeEB struct {
	rules   map[string]bool
	states  map[string]ebtypes.RuleState // state of a rule; a rule with no entry is ENABLED
	puts    []*eventbridge.PutRuleInput
	targets map[string][]ebtypes.Target
	calls   []string
}

func newFakeEB() *fakeEB {
	return &fakeEB{rules: map[string]bool{}, states: map[string]ebtypes.RuleState{}, targets: map[string][]ebtypes.Target{}}
}

func key(bus *string, rule string) string {
	b := aws.ToString(bus)
	b = strings.TrimPrefix(b, "arn:aws:events:us-east-2:111122223333:event-bus/")
	return b + "|" + rule
}

func (f *fakeEB) PutRule(_ context.Context, in *eventbridge.PutRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error) {
	f.calls = append(f.calls, "PutRule "+aws.ToString(in.Name))
	f.rules[key(in.EventBusName, aws.ToString(in.Name))] = true
	f.states[key(in.EventBusName, aws.ToString(in.Name))] = in.State
	f.puts = append(f.puts, in)
	return &eventbridge.PutRuleOutput{RuleArn: aws.String(ruleARN(aws.ToString(in.EventBusName), aws.ToString(in.Name)))}, nil
}

func (f *fakeEB) DescribeRule(_ context.Context, in *eventbridge.DescribeRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error) {
	f.calls = append(f.calls, "DescribeRule "+aws.ToString(in.Name))
	k := key(in.EventBusName, aws.ToString(in.Name))
	if !f.rules[k] {
		return nil, &ebtypes.ResourceNotFoundException{Message: aws.String("no rule")}
	}
	st, ok := f.states[k]
	if !ok {
		st = ebtypes.RuleStateEnabled
	}
	return &eventbridge.DescribeRuleOutput{Name: in.Name, State: st}, nil
}

func (f *fakeEB) PutTargets(_ context.Context, in *eventbridge.PutTargetsInput, _ ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error) {
	f.calls = append(f.calls, "PutTargets "+aws.ToString(in.Rule))
	k := key(in.EventBusName, aws.ToString(in.Rule))
	for _, t := range in.Targets {
		replaced := false
		for i := range f.targets[k] {
			if aws.ToString(f.targets[k][i].Id) == aws.ToString(t.Id) {
				f.targets[k][i], replaced = t, true
			}
		}
		if !replaced {
			f.targets[k] = append(f.targets[k], t)
		}
	}
	return &eventbridge.PutTargetsOutput{}, nil
}

func (f *fakeEB) ListTargetsByRule(_ context.Context, in *eventbridge.ListTargetsByRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error) {
	f.calls = append(f.calls, "ListTargetsByRule "+aws.ToString(in.Rule))
	return &eventbridge.ListTargetsByRuleOutput{Targets: f.targets[key(in.EventBusName, aws.ToString(in.Rule))]}, nil
}

func (f *fakeEB) RemoveTargets(_ context.Context, in *eventbridge.RemoveTargetsInput, _ ...func(*eventbridge.Options)) (*eventbridge.RemoveTargetsOutput, error) {
	f.calls = append(f.calls, "RemoveTargets "+aws.ToString(in.Rule)+" "+strings.Join(in.Ids, ","))
	k := key(in.EventBusName, aws.ToString(in.Rule))
	var keep []ebtypes.Target
	for _, t := range f.targets[k] {
		if !slices.Contains(in.Ids, aws.ToString(t.Id)) {
			keep = append(keep, t)
		}
	}
	f.targets[k] = keep
	return &eventbridge.RemoveTargetsOutput{}, nil
}

func (f *fakeEB) DeleteRule(_ context.Context, in *eventbridge.DeleteRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.DeleteRuleOutput, error) {
	f.calls = append(f.calls, "DeleteRule "+aws.ToString(in.Name))
	delete(f.rules, key(in.EventBusName, aws.ToString(in.Name)))
	return &eventbridge.DeleteRuleOutput{}, nil
}

func (f *fakeEB) called(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

type fakeLambda struct {
	awsclient.LambdaAPI
	statements []map[string]any
	added      []string
	removed    []string
	mappings   []types.EventSourceMappingConfiguration // the mappings that exist
	created    []*lambda.CreateEventSourceMappingInput
	updated    []*lambda.UpdateEventSourceMappingInput
}

func (f *fakeLambda) ListEventSourceMappings(_ context.Context, in *lambda.ListEventSourceMappingsInput, _ ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	out := &lambda.ListEventSourceMappingsOutput{}
	for _, m := range f.mappings {
		if in.EventSourceArn == nil || aws.ToString(in.EventSourceArn) == aws.ToString(m.EventSourceArn) {
			out.EventSourceMappings = append(out.EventSourceMappings, m)
		}
	}
	return out, nil
}

func (f *fakeLambda) CreateEventSourceMapping(_ context.Context, in *lambda.CreateEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error) {
	f.created = append(f.created, in)
	return &lambda.CreateEventSourceMappingOutput{}, nil
}

func (f *fakeLambda) UpdateEventSourceMapping(_ context.Context, in *lambda.UpdateEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error) {
	f.updated = append(f.updated, in)
	return &lambda.UpdateEventSourceMappingOutput{}, nil
}

func (f *fakeLambda) GetPolicy(context.Context, *lambda.GetPolicyInput, ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	if len(f.statements) == 0 {
		return nil, &types.ResourceNotFoundException{}
	}
	b, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": f.statements})
	return &lambda.GetPolicyOutput{Policy: aws.String(string(b))}, nil
}

func (f *fakeLambda) AddPermission(_ context.Context, in *lambda.AddPermissionInput, _ ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	f.added = append(f.added, aws.ToString(in.StatementId))
	f.statements = append(f.statements, statement(aws.ToString(in.StatementId), aws.ToString(in.SourceArn), testAliasARN))
	return &lambda.AddPermissionOutput{}, nil
}

func (f *fakeLambda) RemovePermission(_ context.Context, in *lambda.RemovePermissionInput, _ ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	f.removed = append(f.removed, aws.ToString(in.StatementId))
	var keep []map[string]any
	for _, s := range f.statements {
		if s["Sid"] != aws.ToString(in.StatementId) {
			keep = append(keep, s)
		}
	}
	f.statements = keep
	return &lambda.RemovePermissionOutput{}, nil
}

func statement(sid, sourceARN, resource string) map[string]any {
	return map[string]any{
		"Sid": sid, "Effect": "Allow", "Principal": map[string]any{"Service": "events.amazonaws.com"},
		"Action": "lambda:InvokeFunction", "Resource": resource,
		"Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": sourceARN}},
	}
}

func ebEvent(extra map[string]any) []map[string]any {
	cfg := map[string]any{"name": "1", "eventBus": testBus, "pattern": map[string]any{"source": []any{"user.tracking"}}}
	for k, v := range extra {
		cfg[k] = v
	}
	return []map[string]any{{"eventBridge": cfg}}
}

func sync(t *testing.T, eb *fakeEB, lam *fakeLambda, events []map[string]any) error {
	t.Helper()
	d := &Deployer{lambda: lam, eventbridge: eb}
	return d.syncEvents(t.Context(), func(string, ...any) {}, testFn, testAlias, "arn:aws:lambda:us-east-2:111122223333:function:"+testFn, testAliasARN, events)
}

// seedServerless is what Serverless left: the rule on the custom bus, its own
// target id on the alias and its own permission statement (not "eb-").
func seedServerless(eb *fakeEB, lam *fakeLambda, targetID, targetARN string) {
	eb.rules["user-tracking-dev|"+slsRule] = true
	eb.targets["user-tracking-dev|"+slsRule] = []ebtypes.Target{{Id: aws.String(targetID), Arn: aws.String(targetARN)}}
	lam.statements = append(lam.statements, statement("usertracking-dev-TrackDasheventEventBridgeLambdaPermission1-XhiDeV4M5LEy", ruleARN(testBus, slsRule), testAliasARN))
}

func TestExplicitRuleNameAdoptsTheServerlessRule(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	seedServerless(eb, lam, "usertracking-dev-track-event-rule-1-target", testAliasARN)

	if err := sync(t, eb, lam, ebEvent(map[string]any{"ruleName": slsRule})); err != nil {
		t.Fatal(err)
	}

	if len(eb.rules) != 1 || !eb.rules["user-tracking-dev|"+slsRule] {
		t.Fatalf("rules = %v, want only the Serverless rule (no <fn>-eb-1)", eb.rules)
	}
	if got := eb.targets["user-tracking-dev|"+slsRule]; len(got) != 1 || aws.ToString(got[0].Id) != "usertracking-dev-track-event-rule-1-target" {
		t.Fatalf("targets = %v, want exactly the existing one", got)
	}
	if len(lam.added) != 0 || len(lam.removed) != 0 {
		t.Fatalf("permission writes added=%v removed=%v, want none: the Serverless statement already allows the rule", lam.added, lam.removed)
	}
	if n := eb.called("RemoveTargets") + eb.called("DeleteRule"); n != 0 {
		t.Fatalf("calls = %v, want no RemoveTargets or DeleteRule", eb.calls)
	}
}

func TestAdoptedRuleKeepsItsOwnTargetIDWhateverItIs(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	seedServerless(eb, lam, "UsertrackingdevtrackeventrulerRandom1", testAliasARN)

	if err := sync(t, eb, lam, ebEvent(map[string]any{"ruleName": slsRule})); err != nil {
		t.Fatal(err)
	}

	got := eb.targets["user-tracking-dev|"+slsRule]
	if len(got) != 1 || aws.ToString(got[0].Id) != "UsertrackingdevtrackeventrulerRandom1" {
		t.Fatalf("targets = %v, want the Serverless target id kept and no second target", got)
	}
}

func TestAdoptedRuleReplacesATargetOnTheUnqualifiedFunction(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	seedServerless(eb, lam, "sls-target", "arn:aws:lambda:us-east-2:111122223333:function:"+testFn)
	eb.targets["user-tracking-dev|"+slsRule] = append(eb.targets["user-tracking-dev|"+slsRule], ebtypes.Target{Id: aws.String("other"), Arn: aws.String("arn:aws:sqs:us-east-2:111122223333:q")})

	if err := sync(t, eb, lam, ebEvent(map[string]any{"ruleName": slsRule})); err != nil {
		t.Fatal(err)
	}

	var ids []string
	for _, tg := range eb.targets["user-tracking-dev|"+slsRule] {
		ids = append(ids, aws.ToString(tg.Id)+"="+aws.ToString(tg.Arn))
	}
	slices.Sort(ids)
	want := []string{"other=arn:aws:sqs:us-east-2:111122223333:q", "usertracking-dev-track-event-rule-1-target=" + testAliasARN}
	if !slices.Equal(ids, want) {
		t.Fatalf("targets = %v, want %v: one alias target, the foreign target untouched, the unqualified one gone", ids, want)
	}
}

func TestAdoptedRuleAddsPermissionWhenTheExistingOneIsForAnotherQualifier(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	seedServerless(eb, lam, "t", testAliasARN)
	lam.statements[0] = statement("sls", ruleARN(testBus, slsRule), "arn:aws:lambda:us-east-2:111122223333:function:"+testFn)

	if err := sync(t, eb, lam, ebEvent(map[string]any{"ruleName": slsRule})); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(lam.added, []string{"eb-" + slsRule}) {
		t.Fatalf("added = %v, want the eb- statement for the alias", lam.added)
	}
}

func TestSecondRunAddsNothing(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	events := ebEvent(nil)
	for i := 0; i < 2; i++ {
		if err := sync(t, eb, lam, events); err != nil {
			t.Fatal(err)
		}
	}
	if len(lam.added) != 1 {
		t.Fatalf("AddPermission calls = %v, want one over two runs", lam.added)
	}
	if got := eb.targets["user-tracking-dev|"+testFn+"-eb-1"]; len(got) != 1 {
		t.Fatalf("targets = %v, want one", got)
	}
}

func TestRuleCreatedByDeployIsRemovedWhenNoLongerDeclared(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	// First deploy declares fn-eb-1 and fn-schedule-tick; the second only the schedule.
	first := append(ebEvent(nil), map[string]any{"schedule": map[string]any{"name": "tick", "rate": "rate(1 hour)"}})
	if err := sync(t, eb, lam, first); err != nil {
		t.Fatal(err)
	}
	second := []map[string]any{{"schedule": map[string]any{"name": "tick", "rate": "rate(1 hour)"}}}
	if err := sync(t, eb, lam, second); err != nil {
		t.Fatal(err)
	}

	if eb.rules["user-tracking-dev|"+testFn+"-eb-1"] {
		t.Fatalf("rules = %v, the rule draft-deploy created must be deleted", eb.rules)
	}
	if !eb.rules["|"+testFn+"-schedule-tick"] {
		t.Fatalf("rules = %v, the declared schedule must stay", eb.rules)
	}
	if !slices.Equal(lam.removed, []string{"eb-" + testFn + "-eb-1"}) {
		t.Fatalf("removed permissions = %v", lam.removed)
	}
}

func TestDeclaredServerlessRuleIsNotStaleAndANewBuiltRuleIsAdded(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	seedServerless(eb, lam, "t", testAliasARN)
	// A rule draft-deploy created earlier is stale; the Serverless one is declared by ruleName.
	events := []map[string]any{{"schedule": map[string]any{"name": "tick", "rate": "rate(1 hour)"}}}
	if err := sync(t, eb, lam, events); err != nil {
		t.Fatal(err)
	}
	if err := sync(t, eb, lam, ebEvent(map[string]any{"ruleName": slsRule})); err != nil {
		t.Fatal(err)
	}
	if !eb.rules["user-tracking-dev|"+slsRule] {
		t.Fatal("the adopted rule was deleted")
	}
	if eb.rules["|"+testFn+"-schedule-tick"] {
		t.Fatal("the schedule draft-deploy created and no longer declared must be deleted")
	}
}

func TestAdoptedRuleNoLongerDeclaredIsNeverDeleted(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	seedServerless(eb, lam, "t", testAliasARN)
	// The adopted rule also has an eb- statement (the Serverless one was for another qualifier).
	lam.statements = append(lam.statements, statement("eb-"+slsRule, ruleARN(testBus, slsRule), testAliasARN))

	if err := sync(t, eb, lam, []map[string]any{{"schedule": map[string]any{"name": "tick", "rate": "rate(1 hour)"}}}); err != nil {
		t.Fatal(err)
	}
	if !eb.rules["user-tracking-dev|"+slsRule] {
		t.Fatal("a rule draft-deploy did not name was deleted")
	}
	if n := eb.called("DeleteRule " + slsRule); n != 0 {
		t.Fatalf("calls = %v", eb.calls)
	}
}

func TestScheduleWithExplicitRuleNameAdoptsRuleAndUpdatesInput(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	const rule = "players-v2-dev-sync-rule-1"
	eb.rules["|"+rule] = true
	eb.targets["|"+rule] = []ebtypes.Target{{Id: aws.String("sls-id"), Arn: aws.String(testAliasARN), Input: aws.String(`{"old":true}`)}}
	lam.statements = append(lam.statements, statement("sls-perm", ruleARN("", rule), testAliasARN))

	events := []map[string]any{{"schedule": map[string]any{"name": "1", "ruleName": rule, "rate": "rate(5 minutes)", "input": map[string]any{"new": true}}}}
	if err := sync(t, eb, lam, events); err != nil {
		t.Fatal(err)
	}

	got := eb.targets["|"+rule]
	if len(got) != 1 || aws.ToString(got[0].Id) != "sls-id" || aws.ToString(got[0].Input) != `{"new":true}` {
		t.Fatalf("targets = %v, want the same target id with the new input", got)
	}
	if len(eb.rules) != 1 || len(lam.added) != 0 {
		t.Fatalf("rules=%v added=%v, want no second rule and no second permission", eb.rules, lam.added)
	}
}

func TestInvalidExplicitRuleNameIsRefusedBeforeAnyWrite(t *testing.T) {
	for _, kind := range []string{"eventBridge", "schedule"} {
		eb, lam := newFakeEB(), &fakeLambda{}
		cfg := map[string]any{"name": "1", "ruleName": "bad name!", "rate": "rate(1 hour)", "pattern": map[string]any{}}
		err := sync(t, eb, lam, []map[string]any{{kind: cfg}})
		if err == nil || !strings.Contains(err.Error(), "ruleName") {
			t.Fatalf("%s: err = %v", kind, err)
		}
		if len(eb.calls) != 0 {
			t.Fatalf("%s: calls = %v", kind, eb.calls)
		}
	}
}

// A schedule rule declared with ruleName is never stale, and one adopted earlier is never
// deleted, even when the alias policy has the "eb-<rule>" statement draft-deploy adds and the
// name has the shape draft-deploy builds.
func TestScheduleRuleDeclaredWithRuleNameIsNeverDeleted(t *testing.T) {
	const serverlessRule = "players-v2-dev-TriggersyncteamplayersEventsRuleSche-YBgZwsOWJRE4"
	builtShape := testFn + "-schedule-adopted"
	tests := []struct {
		name     string
		ruleName string // the explicit ruleName of the schedule that stays declared
		adopted  string // a rule that exists, has the eb- statement and is no longer declared ("" = none)
		keep     []string
	}{
		{name: "declared Serverless name", ruleName: serverlessRule, keep: []string{serverlessRule}},
		{name: "declared name with the built shape", ruleName: builtShape, keep: []string{builtShape}},
		{name: "adopted rule no longer declared keeps living", ruleName: testFn + "-schedule-other", adopted: serverlessRule, keep: []string{serverlessRule, testFn + "-schedule-other"}},
		{name: "built-shape rule declared elsewhere is kept next to a no longer declared Serverless one", ruleName: builtShape, adopted: serverlessRule, keep: []string{builtShape, serverlessRule}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eb, lam := newFakeEB(), &fakeLambda{}
			for _, rule := range []string{tc.ruleName, tc.adopted} {
				if rule == "" {
					continue
				}
				eb.rules["|"+rule] = true
				eb.targets["|"+rule] = []ebtypes.Target{{Id: aws.String("t-" + rule), Arn: aws.String(testAliasARN)}}
				lam.statements = append(lam.statements, statement("eb-"+rule, ruleARN("", rule), testAliasARN))
			}
			events := []map[string]any{{"schedule": map[string]any{"name": "1", "ruleName": tc.ruleName, "rate": "rate(1 hour)"}}}
			if err := sync(t, eb, lam, events); err != nil {
				t.Fatal(err)
			}
			for _, rule := range tc.keep {
				if !eb.rules["|"+rule] {
					t.Errorf("rule %s was deleted; calls = %v", rule, eb.calls)
				}
				if n := eb.called("DeleteRule " + rule); n != 0 {
					t.Errorf("DeleteRule %s called %d times", rule, n)
				}
			}
		})
	}
}
