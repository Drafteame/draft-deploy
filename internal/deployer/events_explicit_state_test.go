package deployer

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

func eventsWithState(enabled bool) []map[string]any {
	return []map[string]any{
		{"sqs": map[string]any{"arn": testQueue, "batchSize": 5, "enabled": enabled}},
		{"kinesis": map[string]any{"arn": testStream, "batchSize": 5, "enabled": enabled}},
		{"schedule": map[string]any{"name": "nightly", "rate": "rate(1 day)", "enabled": enabled}},
	}
}

func wantRuleState(enabled bool) ebtypes.RuleState {
	if enabled {
		return ebtypes.RuleStateEnabled
	}

	return ebtypes.RuleStateDisabled
}

func TestAnExplicitStateIsTheStateOfANewTrigger(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		eb, lam := newFakeEB(), &fakeLambda{}

		logs, err := syncLogged(t, eb, lam, eventsWithState(enabled))
		if err != nil {
			t.Fatal(err)
		}

		if len(lam.created) != 2 {
			t.Fatalf("created %d", len(lam.created))
		}

		for _, c := range lam.created {
			if c.Enabled == nil || *c.Enabled != enabled {
				t.Fatalf("enabled=%v: created with Enabled = %v", enabled, c.Enabled)
			}
		}

		if len(eb.puts) != 1 || eb.puts[0].State != wantRuleState(enabled) {
			t.Fatalf("enabled=%v: puts = %+v", enabled, eb.puts)
		}

		if warned(logs, "") != 0 {
			t.Fatalf("logs = %v", logs)
		}
	}
}

func TestAnExplicitStateIsAppliedToAnExistingTrigger(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		live := map[bool]string{true: "Disabled", false: "Enabled"}[enabled]
		eb := newFakeEB()
		rule := testFn + "-schedule-nightly"
		eb.rules["|"+rule] = true
		eb.states["|"+rule] = wantRuleState(!enabled)
		lam := &fakeLambda{mappings: []types.EventSourceMappingConfiguration{
			{UUID: aws.String("u1"), EventSourceArn: aws.String(testQueue), State: aws.String(live)},
			{UUID: aws.String("u2"), EventSourceArn: aws.String(testStream), State: aws.String(live)},
		}}

		logs, err := syncLogged(t, eb, lam, eventsWithState(enabled))
		if err != nil {
			t.Fatal(err)
		}

		if len(lam.updated) != 2 || len(lam.created) != 0 {
			t.Fatalf("updated %d created %d", len(lam.updated), len(lam.created))
		}

		for _, u := range lam.updated {
			if u.Enabled == nil || *u.Enabled != enabled {
				t.Fatalf("enabled=%v: the update sent Enabled = %v", enabled, u.Enabled)
			}
		}

		if len(eb.puts) != 1 || eb.puts[0].State != wantRuleState(enabled) {
			t.Fatalf("enabled=%v: puts = %+v", enabled, eb.puts)
		}

		if warned(logs, "") != 0 {
			t.Fatalf("an explicit state warns: %v", logs)
		}
	}
}

func TestAnEventBridgeRuleTakesTheExplicitState(t *testing.T) {
	eb, lam := newFakeEB(), &fakeLambda{}
	seedServerless(eb, lam, "usertracking-dev-track-event-rule-1-target", testAliasARN)

	if _, err := syncLogged(t, eb, lam, ebEvent(map[string]any{"ruleName": slsRule, "enabled": false})); err != nil {
		t.Fatal(err)
	}

	if len(eb.puts) != 1 || eb.puts[0].State != ebtypes.RuleStateDisabled {
		t.Fatalf("puts = %+v, want DISABLED", eb.puts)
	}
}
