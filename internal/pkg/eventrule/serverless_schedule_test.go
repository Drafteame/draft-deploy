package eventrule

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/smithy-go"
)

// fakeRules is a RuleAPI that pages like EventBridge: pageSize items per call and a NextToken
// (the index of the next item) until the list ends. pageSize 0 returns everything in one page.
type fakeRules struct {
	rules      map[string][]string // rule name -> ARNs of its targets
	listErr    error
	targetsErr error
	pageSize   int
	listCalls  int
	tgtCalls   int
}

func page[T any](items []T, size int, token *string) (out []T, next *string) {
	start := 0
	if token != nil {
		start, _ = strconv.Atoi(*token)
	}
	if size <= 0 || start+size >= len(items) {
		return items[start:], nil
	}
	return items[start : start+size], aws.String(strconv.Itoa(start + size))
}

func (f *fakeRules) ListRules(_ context.Context, in *eventbridge.ListRulesInput, _ ...func(*eventbridge.Options)) (*eventbridge.ListRulesOutput, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	var names []string
	for name := range f.rules {
		if strings.HasPrefix(name, aws.ToString(in.NamePrefix)) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	items, next := page(names, f.pageSize, in.NextToken)
	out := &eventbridge.ListRulesOutput{NextToken: next}
	for _, n := range items {
		out.Rules = append(out.Rules, ebtypes.Rule{Name: aws.String(n)})
	}
	return out, nil
}

func (f *fakeRules) ListTargetsByRule(_ context.Context, in *eventbridge.ListTargetsByRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error) {
	f.tgtCalls++
	if f.targetsErr != nil {
		return nil, f.targetsErr
	}
	items, next := page(f.rules[aws.ToString(in.Rule)], f.pageSize, in.NextToken)
	out := &eventbridge.ListTargetsByRuleOutput{NextToken: next}
	for _, arn := range items {
		out.Targets = append(out.Targets, ebtypes.Target{Arn: aws.String(arn)})
	}
	return out, nil
}

func arn(function string) string {
	return "arn:aws:lambda:us-east-2:1:function:" + function + ":live"
}

func TestNormalizeFunctionKey(t *testing.T) {
	for in, want := range map[string]string{"triggersyncteamplayers": "Triggersyncteamplayers", "sync-team_x": "SyncDashteamUnderscorex"} {
		if got := NormalizeFunctionKey(in); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
}

func TestServerlessSchedulePrefixIsCutAt51(t *testing.T) {
	got := ServerlessSchedulePrefix("players-v2", "dev", "triggersyncteamplayers")
	if got != "players-v2-dev-TriggersyncteamplayersEventsRuleSche" || len(got) != 51 {
		t.Fatalf("prefix = %q (%d)", got, len(got))
	}
	if got := ServerlessSchedulePrefix("svc", "dev", "fn"); got != "svc-dev-FnEventsRuleSchedule" {
		t.Fatalf("short prefix = %q", got)
	}
}

func TestCheckUndeclaredServerlessSchedules(t *testing.T) {
	const long = "reprocesspendingexternalidentityvalidations"
	longPrefix := ServerlessSchedulePrefix("kyc", "dev", long)
	ruleA, ruleB := longPrefix+"-AAAAAAAAAAAA", longPrefix+"-BBBBBBBBBBBB"
	short := "svc-dev-FnEventsRuleSchedule1-ABCDEFGHIJKL"
	fnShort := ServerlessScheduleFunction{Key: "fn", AWSName: "svc-dev-fn"}
	fnLong := ServerlessScheduleFunction{Key: long, AWSName: "kyc-dev-" + long}
	with := func(f ServerlessScheduleFunction, declared ...string) ServerlessScheduleFunction {
		f.Declared = map[string]bool{}
		for _, d := range declared {
			f.Declared[d] = true
		}
		return f
	}
	tests := []struct {
		name    string
		svc     string
		rules   map[string][]string
		fns     []ServerlessScheduleFunction
		wantErr []string // substrings; nil = ok
	}{
		{name: "zero live rules", svc: "svc", rules: map[string][]string{}, fns: []ServerlessScheduleFunction{with(fnShort)}},
		{name: "one Serverless rule pointing at the function and declared", svc: "svc", rules: map[string][]string{short: {arn("svc-dev-fn")}}, fns: []ServerlessScheduleFunction{with(fnShort, short)}},
		{name: "one undeclared rule fails", svc: "svc", rules: map[string][]string{short: {arn("svc-dev-fn")}}, fns: []ServerlessScheduleFunction{with(fnShort)}, wantErr: []string{short, "svc-dev-fn", "ruleName"}},
		{name: "a rule with the prefix that targets another function is ignored", svc: "svc", rules: map[string][]string{short: {arn("svc-dev-other")}}, fns: []ServerlessScheduleFunction{with(fnShort)}},
		{name: "the same prefix in another service is ignored", svc: "svc", rules: map[string][]string{"other-dev-FnEventsRuleSchedule1-ABCDEFGHIJKL": {arn("other-dev-fn")}}, fns: []ServerlessScheduleFunction{with(fnShort)}},
		{name: "two schedules with the same truncated prefix and only one declared fails", svc: "kyc", rules: map[string][]string{ruleA: {arn(fnLong.AWSName)}, ruleB: {arn(fnLong.AWSName)}}, fns: []ServerlessScheduleFunction{with(fnLong, ruleA)}, wantErr: []string{ruleB}},
		{name: "both declared", svc: "kyc", rules: map[string][]string{ruleA: {arn(fnLong.AWSName)}, ruleB: {arn(fnLong.AWSName)}}, fns: []ServerlessScheduleFunction{with(fnLong, ruleA, ruleB)}},
		{name: "every undeclared rule is listed", svc: "kyc", rules: map[string][]string{ruleA: {arn(fnLong.AWSName)}, ruleB: {arn(fnLong.AWSName)}}, fns: []ServerlessScheduleFunction{with(fnLong)}, wantErr: []string{ruleA, ruleB}},
		{name: "a rule built by draft-deploy is not a Serverless rule", svc: "svc", rules: map[string][]string{"svc-dev-fn-schedule-1": {arn("svc-dev-fn")}}, fns: []ServerlessScheduleFunction{with(fnShort)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckUndeclaredServerlessSchedules(context.Background(), &fakeRules{rules: tc.rules}, tc.svc, "dev", tc.fns)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			var undeclared *UndeclaredRulesError
			if !errors.As(err, &undeclared) {
				t.Fatalf("err = %v, want *UndeclaredRulesError", err)
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error does not mention %q: %v", want, err)
				}
			}
		})
	}
}

func TestCheckUndeclaredServerlessSchedulesFailsClosedOnReadErrors(t *testing.T) {
	fn := ServerlessScheduleFunction{Key: "fn", AWSName: "svc-dev-fn", Declared: map[string]bool{}}
	rule := "svc-dev-FnEventsRuleSchedule1-ABCDEFGHIJKL"
	boom := errors.New("access denied")
	for name, api := range map[string]*fakeRules{
		"list rules":   {rules: map[string][]string{}, listErr: boom},
		"list targets": {rules: map[string][]string{rule: {arn("svc-dev-fn")}}, targetsErr: boom},
	} {
		err := CheckUndeclaredServerlessSchedules(context.Background(), api, "svc", "dev", []ServerlessScheduleFunction{fn})
		var undeclared *UndeclaredRulesError
		if err == nil || errors.As(err, &undeclared) || !errors.Is(err, boom) {
			t.Errorf("%s: err = %v, want the read error", name, err)
		}
	}
}

func TestCheckUndeclaredServerlessSchedulesNoFunctionsReadsNothing(t *testing.T) {
	api := &fakeRules{listErr: errors.New("must not be called")}
	if err := CheckUndeclaredServerlessSchedules(context.Background(), api, "svc", "dev", nil); err != nil {
		t.Fatal(err)
	}
}

func TestCheckUndeclaredServerlessSchedulesPagesThroughListRules(t *testing.T) {
	fn := ServerlessScheduleFunction{Key: "fn", AWSName: "svc-dev-fn", Declared: map[string]bool{}}
	late := "svc-dev-FnEventsRuleSchedule9-ZZZZZZZZZZZZ" // sorts last: it is on page 2 with pageSize 2
	rules := map[string][]string{
		"svc-dev-AEventsRuleSchedule1-AAAAAAAAAAAA": {arn("svc-dev-a")},
		"svc-dev-BEventsRuleSchedule1-BBBBBBBBBBBB": {arn("svc-dev-b")},
		late: {arn("svc-dev-fn")},
	}
	api := &fakeRules{rules: rules, pageSize: 2}
	err := CheckUndeclaredServerlessSchedules(context.Background(), api, "svc", "dev", []ServerlessScheduleFunction{fn})
	if err == nil || !strings.Contains(err.Error(), late) {
		t.Fatalf("a rule on page 2 of ListRules must be found, got %v", err)
	}
	if api.listCalls != 2 {
		t.Fatalf("ListRules calls = %d, want 2 pages", api.listCalls)
	}
}

func TestCheckUndeclaredServerlessSchedulesPagesThroughListTargetsByRule(t *testing.T) {
	fn := ServerlessScheduleFunction{Key: "fn", AWSName: "svc-dev-fn", Declared: map[string]bool{}}
	rule := "svc-dev-FnEventsRuleSchedule1-ABCDEFGHIJKL"
	// The function is the third target: with pageSize 2 it is on page 2 of ListTargetsByRule.
	api := &fakeRules{rules: map[string][]string{rule: {arn("svc-dev-x"), arn("svc-dev-y"), arn("svc-dev-fn")}}, pageSize: 2}
	err := CheckUndeclaredServerlessSchedules(context.Background(), api, "svc", "dev", []ServerlessScheduleFunction{fn})
	if err == nil || !strings.Contains(err.Error(), rule) {
		t.Fatalf("a target on page 2 of ListTargetsByRule must be found, got %v", err)
	}
	if api.tgtCalls != 2 {
		t.Fatalf("ListTargetsByRule calls = %d, want 2 pages", api.tgtCalls)
	}
}

func TestCheckUndeclaredServerlessSchedulesNamesTheMissingPermission(t *testing.T) {
	rule := "svc-dev-FnEventsRuleSchedule1-ABCDEFGHIJKL"
	fn := ServerlessScheduleFunction{Key: "fn", AWSName: "svc-dev-fn", Declared: map[string]bool{}}
	for _, code := range []string{"AccessDeniedException", "AccessDenied"} {
		denied := &smithy.GenericAPIError{Code: code, Message: "not authorized"}
		for action, api := range map[string]*fakeRules{
			"events:ListRules":         {rules: map[string][]string{}, listErr: denied},
			"events:ListTargetsByRule": {rules: map[string][]string{rule: {arn("svc-dev-fn")}}, targetsErr: denied},
		} {
			err := CheckUndeclaredServerlessSchedules(context.Background(), api, "svc", "dev", []ServerlessScheduleFunction{fn})
			var missing *MissingPermissionError
			if !errors.As(err, &missing) || missing.Action != action {
				t.Fatalf("%s/%s: err = %v, want a MissingPermissionError for the action", code, action, err)
			}
			if !strings.Contains(err.Error(), action) || !strings.Contains(err.Error(), "DraftDeployRecovery") {
				t.Errorf("%s/%s: message does not name the action and the policy: %v", code, action, err)
			}
		}
	}
	// Any other API error stays a plain read error.
	other := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "slow down"}
	err := CheckUndeclaredServerlessSchedules(context.Background(), &fakeRules{rules: map[string][]string{}, listErr: other}, "svc", "dev", []ServerlessScheduleFunction{fn})
	var missing *MissingPermissionError
	if err == nil || errors.As(err, &missing) {
		t.Fatalf("a throttle is not a missing permission: %v", err)
	}
}
