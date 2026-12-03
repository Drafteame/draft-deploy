package deployer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

const testQueue = "arn:aws:sqs:us-east-2:111122223333:q"
const testStream = "arn:aws:kinesis:us-east-2:111122223333:stream/s1"

func scheduleEvent() []map[string]any {
	return []map[string]any{{"schedule": map[string]any{"name": "nightly", "rate": "rate(1 day)"}}}
}

// syncLogged is sync that keeps what the deployer logs.
func syncLogged(t *testing.T, eb *fakeEB, lam *fakeLambda, events []map[string]any) (logs []string, err error) {
	t.Helper()
	d := &Deployer{lambda: lam, eventbridge: eb}
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	err = d.syncEvents(t.Context(), logf, testFn, testAlias, "arn:aws:lambda:us-east-2:111122223333:function:"+testFn, testAliasARN, events)
	return logs, err
}

func warned(logs []string, substr string) int {
	n := 0
	for _, l := range logs {
		if strings.Contains(l, "warning") && strings.Contains(l, substr) {
			n++
		}
	}
	return n
}

func TestANewRuleIsCreatedEnabled(t *testing.T) {
	for name, ev := range map[string][]map[string]any{"eventBridge": ebEvent(nil), "schedule": scheduleEvent()} {
		t.Run(name, func(t *testing.T) {
			eb, lam := newFakeEB(), &fakeLambda{}
			logs, err := syncLogged(t, eb, lam, ev)
			if err != nil {
				t.Fatal(err)
			}
			if len(eb.puts) != 1 || eb.puts[0].State != ebtypes.RuleStateEnabled {
				t.Fatalf("puts = %+v", eb.puts)
			}
			if warned(logs, "") != 0 {
				t.Fatalf("logs = %v", logs)
			}
		})
	}
}

func TestAnUpdateKeepsADisabledRuleDisabledAndWarns(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	seedServerless(eb, lam, "usertracking-dev-track-event-rule-1-target", testAliasARN)
	eb.states["user-tracking-dev|"+slsRule] = ebtypes.RuleStateDisabled

	logs, err := syncLogged(t, eb, lam, ebEvent(map[string]any{"ruleName": slsRule}))
	if err != nil {
		t.Fatal(err)
	}
	if len(eb.puts) != 1 || eb.puts[0].State != ebtypes.RuleStateDisabled {
		t.Fatalf("puts = %+v, want the live DISABLED state", eb.puts)
	}
	if warned(logs, slsRule) != 1 {
		t.Fatalf("logs = %v, want one warning with the rule name", logs)
	}
}

func TestAnUpdateKeepsAnEnabledRuleEnabled(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	seedServerless(eb, lam, "usertracking-dev-track-event-rule-1-target", testAliasARN)

	logs, err := syncLogged(t, eb, lam, ebEvent(map[string]any{"ruleName": slsRule}))
	if err != nil {
		t.Fatal(err)
	}
	if len(eb.puts) != 1 || eb.puts[0].State != ebtypes.RuleStateEnabled {
		t.Fatalf("puts = %+v", eb.puts)
	}
	if warned(logs, "") != 0 {
		t.Fatalf("logs = %v", logs)
	}
}

func TestAnUpdateKeepsADisabledScheduleDisabled(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	rule := testFn + "-schedule-nightly"
	eb.rules["|"+rule] = true
	eb.states["|"+rule] = ebtypes.RuleStateDisabled

	logs, err := syncLogged(t, eb, lam, scheduleEvent())
	if err != nil {
		t.Fatal(err)
	}
	if len(eb.puts) != 1 || eb.puts[0].State != ebtypes.RuleStateDisabled || warned(logs, rule) != 1 {
		t.Fatalf("puts = %+v, logs = %v", eb.puts, logs)
	}
}

func TestAnUpdateOfAMappingNeverSendsEnabled(t *testing.T) {
	events := []map[string]any{
		{"sqs": map[string]any{"arn": testQueue, "batchSize": 5}},
		{"kinesis": map[string]any{"arn": testStream, "batchSize": 5}},
	}
	for _, state := range []string{"Enabled", "Disabled"} {
		t.Run(state, func(t *testing.T) {
			eb := newFakeEB()
			lam := &fakeLambda{mappings: []types.EventSourceMappingConfiguration{
				{UUID: aws.String("u1"), EventSourceArn: aws.String(testQueue), State: aws.String(state)},
				{UUID: aws.String("u2"), EventSourceArn: aws.String(testStream), State: aws.String(state)},
			}}
			logs, err := syncLogged(t, eb, lam, events)
			if err != nil {
				t.Fatal(err)
			}
			if len(lam.updated) != 2 || len(lam.created) != 0 {
				t.Fatalf("updated %d created %d", len(lam.updated), len(lam.created))
			}
			for _, u := range lam.updated {
				if u.Enabled != nil {
					t.Fatalf("the update sent Enabled = %v", *u.Enabled)
				}
			}
			want := 0
			if state == "Disabled" {
				want = 2
			}
			if got := warned(logs, "event source mapping"); got != want {
				t.Fatalf("warnings = %d, want %d (logs %v)", got, want, logs)
			}
		})
	}
}

func TestANewMappingIsCreatedEnabled(t *testing.T) {
	events := []map[string]any{
		{"sqs": map[string]any{"arn": testQueue}},
		{"kinesis": map[string]any{"arn": testStream}},
	}
	lam := &fakeLambda{}
	if _, err := syncLogged(t, newFakeEB(), lam, events); err != nil {
		t.Fatal(err)
	}
	if len(lam.created) != 2 {
		t.Fatalf("created %d", len(lam.created))
	}
	for _, c := range lam.created {
		if c.Enabled == nil || !*c.Enabled {
			t.Fatalf("created with Enabled = %v", c.Enabled)
		}
	}
}
