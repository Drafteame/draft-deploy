package eventrule

import (
	"slices"
	"strings"
	"testing"
)

const alias = "arn:aws:lambda:us-east-2:1:function:svc-dev-fn:live"

func TestNames(t *testing.T) {
	if got := EventBridgeName("svc-dev-fn", "1", ""); got != "svc-dev-fn-eb-1" {
		t.Fatal(got)
	}
	if got := ScheduleName("svc-dev-fn", "1", ""); got != "svc-dev-fn-schedule-1" {
		t.Fatal(got)
	}
	if got := EventBridgeName("svc-dev-fn", "1", "svc-dev-fn-rule-1"); got != "svc-dev-fn-rule-1" {
		t.Fatal(got)
	}
	if got := ScheduleName("svc-dev-fn", "1", "svc-dev-fn-rule-2"); got != "svc-dev-fn-rule-2" {
		t.Fatal(got)
	}
	if ValidateExplicit("a b") == nil || ValidateExplicit("") != nil || ValidateExplicit("svc-dev-fn-rule-1") != nil {
		t.Fatal("ValidateExplicit")
	}
}

func TestBuiltByDeploy(t *testing.T) {
	for rule, want := range map[string]bool{"fn-eb-1": true, "fn-schedule-x": true, "fn-rule-1": false, "other-eb-1": false} {
		if got := BuiltByDeploy("fn", rule); got != want {
			t.Errorf("%s = %v", rule, got)
		}
	}
}

func TestBusName(t *testing.T) {
	for in, want := range map[string]string{"": "", "default": "", "bus": "bus", "arn:aws:events:us-east-2:1:event-bus/user-tracking-dev": "user-tracking-dev", "arn:aws:events:us-east-2:1:event-bus/default": ""} {
		if got := BusName(in); got != want {
			t.Errorf("%q = %q", in, got)
		}
	}
	if BusFromRuleARN("arn:aws:events:r:1:rule/b/x") != "b" || BusFromRuleARN("arn:aws:events:r:1:rule/x") != "" {
		t.Fatal("BusFromRuleARN")
	}
}

func TestPlanTargets(t *testing.T) {
	unq := "arn:aws:lambda:us-east-2:1:function:svc-dev-fn"
	cases := map[string]struct {
		in     []Target
		keep   string
		remove []string
	}{
		"none":                   {nil, "r-target", nil},
		"own id on alias":        {[]Target{{"sls", alias}}, "sls", nil},
		"draft id wins":          {[]Target{{"sls", alias}, {"r-target", alias}}, "r-target", []string{"sls"}},
		"first by id":            {[]Target{{"b", alias}, {"a", alias}}, "a", []string{"b"}},
		"unqualified adopted":    {[]Target{{"sls", unq}}, "sls", nil},
		"alias and unqualified":  {[]Target{{"sls", unq}, {"a", alias}}, "a", []string{"sls"}},
		"unqualified and own id": {[]Target{{"sls", unq}, {"r-target", unq}}, "r-target", []string{"sls"}},
		"foreign kept":           {[]Target{{"sls", alias}, {"x", "arn:aws:sqs:us-east-2:1:q"}}, "sls", nil},
		"other alias is a dup":   {[]Target{{"sls", alias}, {"v", "arn:aws:lambda:us-east-2:1:function:svc-dev-fn:other"}}, "sls", []string{"v"}},
		"other function kept":    {[]Target{{"sls", alias}, {"o", "arn:aws:lambda:us-east-2:1:function:svc-dev-fn2:live"}}, "sls", nil},
	}
	for name, c := range cases {
		keep, remove := PlanTargets(c.in, "r", "svc-dev-fn", "live")
		if keep != c.keep || !slices.Equal(remove, c.remove) {
			t.Errorf("%s: keep=%q remove=%v, want %q %v", name, keep, remove, c.keep, c.remove)
		}
	}
}

func TestTargetIDCap(t *testing.T) {
	long := strings.Repeat("r", 64)
	if got := TargetID(long); len(got) != 64 || got != strings.Repeat("r", 57)+"-target" {
		t.Errorf("64-char rule: %q (len %d)", got, len(got))
	}
	if got := TargetID("svc-rule"); got != "svc-rule-target" {
		t.Errorf("short rule: %q", got)
	}
}

func TestPlanTargetsLongRuleNoDrift(t *testing.T) {
	long := "seasons-feature-TriggersyncleagueseasonsEventsRuleS-Rbz92qsJRCWw"
	unq := "arn:aws:lambda:us-east-2:1:function:svc-dev-fn"
	keep, remove := PlanTargets([]Target{{"triggersyncleagueseasonsSchedule", unq}}, long, "svc-dev-fn", "live")
	if keep != "triggersyncleagueseasonsSchedule" || len(remove) != 0 {
		t.Errorf("keep=%q remove=%v", keep, remove)
	}
	if len(TargetID(long)) > 64 {
		t.Errorf("target id longer than 64: %d", len(TargetID(long)))
	}
}

func TestAllowsRule(t *testing.T) {
	rule := "arn:aws:events:us-east-2:1:rule/bus/r"
	doc := `{"Statement":[{"Sid":"x","Effect":"Allow","Principal":{"Service":"events.amazonaws.com"},"Action":"lambda:InvokeFunction","Resource":"` + alias + `","Condition":{"ArnLike":{"AWS:SourceArn":"` + rule + `"}}}]}`
	st, err := ParsePolicy(doc)
	if err != nil {
		t.Fatal(err)
	}
	if !HasRulePermission(st, "svc-dev-fn", "live", rule) {
		t.Fatal("equivalent statement not recognized")
	}
	for name, c := range map[string]struct{ fn, alias, rule string }{
		"other alias": {"svc-dev-fn", "other", rule}, "other function": {"svc-dev-fn2", "live", rule}, "other rule": {"svc-dev-fn", "live", rule + "2"},
	} {
		if HasRulePermission(st, c.fn, c.alias, c.rule) {
			t.Errorf("%s matched", name)
		}
	}
	deny, _ := ParsePolicy(`{"Statement":[{"Effect":"Deny","Principal":"events.amazonaws.com","Action":["lambda:InvokeFunction"],"Resource":["` + alias + `"],"Condition":{"ArnEquals":{"AWS:SourceArn":"` + rule + `"}}}]}`)
	if HasRulePermission(deny, "svc-dev-fn", "live", rule) {
		t.Fatal("a Deny statement allowed the rule")
	}
	if _, err := ParsePolicy("{"); err == nil {
		t.Fatal("want a parse error")
	}
}
