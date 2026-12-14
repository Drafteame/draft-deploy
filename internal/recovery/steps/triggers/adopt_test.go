package triggers_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

const (
	slsRule     = "svc-dev-users-rule-1"
	slsTarget   = "svc-dev-users-rule-1-target"
	slsStmt     = "svc-dev-users-TrackLambdaPermissionEventsRuleSchedule1-AbC123"
	unqualified = "arn:aws:lambda:us-east-1:123456789012:function:svc-dev-users"
)

// seedServerless is what Serverless left for a rule: the rule, its own target id
// on the alias and its own permission statement (not "eb-").
func (f *fakeAWS) seedServerless(rule, targetID, targetARN string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	arn := "arn:aws:events:us-east-1:123456789012:rule/" + rule
	f.rules[rule] = &eventbridge.DescribeRuleOutput{Name: aws.String(rule), Arn: aws.String(arn), State: ebtypes.RuleStateEnabled, ScheduleExpression: aws.String("rate(1 hour)")}
	f.targets[rule] = []ebtypes.Target{{Id: aws.String(targetID), Arn: aws.String(targetARN)}}
	if f.raw == nil {
		f.raw = map[string]map[string]map[string]any{}
	}
	if f.raw["live"] == nil {
		f.raw["live"] = map[string]map[string]any{}
	}
	f.raw["live"][slsStmt] = map[string]any{
		"Sid": slsStmt, "Effect": "Allow", "Principal": map[string]any{"Service": "events.amazonaws.com"},
		"Action": "lambda:InvokeFunction", "Resource": aliasARN,
		"Condition": map[string]any{"ArnLike": map[string]any{"AWS:SourceArn": arn}},
	}
}

func scheduleEvent(extra map[string]any) []map[string]any {
	cfg := map[string]any{"name": "1", "rate": "rate(1 hour)"}
	for k, v := range extra {
		cfg[k] = v
	}
	return []map[string]any{{"schedule": cfg}}
}

func inWith(events []map[string]any) triggers.SyncInput {
	in := syncInput()
	in.Events = events
	return in
}

func TestExplicitRuleNameAdoptsTheRuleTargetAndPermission(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedServerless(slsRule, slsTarget, aliasARN)
	in := inWith(scheduleEvent(map[string]any{"ruleName": slsRule}))
	s := e.steps(e.engine())
	res, err := s.Sync(t.Context(), in)
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if !reflect.DeepEqual(e.aws.ruleNames(), []string{slsRule}) {
		t.Fatalf("rules = %v, want only the Serverless rule", e.aws.ruleNames())
	}
	if got := e.aws.targets[slsRule]; len(got) != 1 || aws.ToString(got[0].Id) != slsTarget {
		t.Fatalf("targets = %v, want the existing one only", got)
	}
	if len(e.aws.added) != 0 || len(e.aws.statements) != 0 {
		t.Fatalf("AddPermission %d, eb- statements %d: the Serverless statement already allows the rule", len(e.aws.added), len(e.aws.statements))
	}
	if e.aws.count("RemoveTargets") != 0 || e.aws.count("DeleteRule") != 0 {
		t.Fatal("the adopted rule lost a target or was deleted")
	}
	if ok, _, err := s.VerifySync(in)(t.Context()); !ok || err != nil {
		t.Fatalf("verify = %v, %v", ok, err)
	}
	if e.aws.puts[0].Name == nil || *e.aws.puts[0].Name != slsRule {
		t.Fatalf("PutRule name = %v", e.aws.puts[0].Name)
	}
}

func TestAnEventBridgeRuleIsAdoptedToo(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedServerless(slsRule, "sls-own-id", aliasARN)
	in := inWith([]map[string]any{{"eventBridge": map[string]any{"name": "1", "ruleName": slsRule, "pattern": map[string]any{"source": []any{"x"}}}}})
	s := e.steps(e.engine())
	if _, err := s.Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if got := e.aws.targets[slsRule]; len(got) != 1 || aws.ToString(got[0].Id) != "sls-own-id" {
		t.Fatalf("targets = %v", got)
	}
	if len(e.aws.added) != 0 {
		t.Fatalf("permissions added: %d", len(e.aws.added))
	}
	if ok, _, err := s.VerifySync(in)(t.Context()); !ok || err != nil {
		t.Fatalf("verify = %v, %v", ok, err)
	}
}

func TestATargetOnTheUnqualifiedFunctionIsReplacedAfterTheAliasTargetIsPut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedServerless(slsRule, "sls-unqualified", unqualified)
	in := inWith(scheduleEvent(map[string]any{"ruleName": slsRule}))
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	got := e.aws.targets[slsRule]
	if len(got) != 1 || aws.ToString(got[0].Id) != slsRule+"-target" || aws.ToString(got[0].Arn) != aliasARN {
		t.Fatalf("targets = %v, want one alias target", got)
	}
	ev := e.log.get()
	if slices.Index(ev, "PutTargets") > slices.Index(ev, "RemoveTargets") || slices.Index(ev, "RemoveTargets") < 0 {
		t.Fatalf("the alias target must be put before the old one is removed: %v", ev)
	}
	for i, name := range ev {
		if (name == "PutTargets" || name == "RemoveTargets" || name == "PutRule") && ev[i-1] != "guard" {
			t.Fatalf("%s is not right after a guard: %v", name, ev)
		}
	}
}

func TestExplicitRuleNameEntersTheStepDigest(t *testing.T) {
	t.Parallel()
	desired := func(rule string) string {
		e := newEnv(t)
		extra := map[string]any{}
		if rule != "" {
			extra["ruleName"] = rule
		}
		if _, err := e.steps(e.engine()).Sync(t.Context(), inWith(scheduleEvent(extra))); err != nil {
			t.Fatal(err)
		}
		return e.ledger()[0].Desired
	}
	built, a, b := desired(""), desired("svc-dev-users-rule-1"), desired("svc-dev-users-rule-2")
	if built == a || a == b || built == b {
		t.Fatalf("the digest does not change with ruleName:\n%s\n%s\n%s", built, a, b)
	}
	if desired("svc-dev-users-rule-1") != a {
		t.Fatal("the digest is not stable")
	}
}

func TestInvalidRuleNameWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, err := e.steps(e.engine()).Sync(t.Context(), inWith(scheduleEvent(map[string]any{"ruleName": "bad name"})))
	if err == nil || !strings.Contains(err.Error(), "invalid input") {
		t.Fatalf("err = %v", err)
	}
	if len(e.log.get()) != 0 || len(e.ledger()) != 0 {
		t.Fatalf("calls %v ledger %v", e.log.get(), e.ledger())
	}
}

func TestRemoveStaleKeepsAdoptedRulesAndRemovesWhatDeployBuilt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedServerless(slsRule, slsTarget, aliasARN)
	e.aws.seedRule(fn + "-eb-old") // draft-deploy built it and the PKL no longer declares it
	// A rule with an eb- statement whose name draft-deploy did not build: never deleted.
	e.aws.seedRule("custom-rule-9")
	en := e.engine()
	s := e.steps(en)
	in := inWith(scheduleEvent(map[string]any{"ruleName": slsRule}))
	if _, err := s.Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	e.validate(en, `{"healthcheck":"passed"}`)
	if _, err := s.RemoveStale(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if got, want := e.aws.ruleNames(), []string{"custom-rule-9", slsRule}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %v, want %v", got, want)
	}
	if _, ok := e.aws.statements["eb-"+fn+"-eb-old"]; ok {
		t.Fatal("the stale permission of the rule draft-deploy built stayed")
	}
	if ok, _, err := s.VerifyRemoveStale(in)(t.Context()); !ok || err != nil {
		t.Fatalf("verify = %v, %v", ok, err)
	}
}
