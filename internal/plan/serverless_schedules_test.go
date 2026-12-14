package plan

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type scheduleRules struct {
	rules map[string]string // rule name -> function ARN it targets
	err   error
}

func (s scheduleRules) ListRules(_ context.Context, in *eventbridge.ListRulesInput, _ ...func(*eventbridge.Options)) (*eventbridge.ListRulesOutput, error) {
	if s.err != nil {
		return nil, s.err
	}
	out := &eventbridge.ListRulesOutput{}
	for name := range s.rules {
		if strings.HasPrefix(name, aws.ToString(in.NamePrefix)) {
			out.Rules = append(out.Rules, ebtypes.Rule{Name: aws.String(name)})
		}
	}
	return out, nil
}

func (s scheduleRules) ListTargetsByRule(_ context.Context, in *eventbridge.ListTargetsByRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error) {
	return &eventbridge.ListTargetsByRuleOutput{Targets: []ebtypes.Target{{Arn: aws.String(s.rules[aws.ToString(in.Rule)])}}}, nil
}

func scheduleService(ruleName string) *config.ServiceConfig {
	schedule := map[string]any{"name": "1", "rate": "rate(1 hour)"}
	if ruleName != "" {
		schedule["ruleName"] = ruleName
	}
	return &config.ServiceConfig{Name: "players-v2", Stage: "dev", Alias: "live", Functions: map[string]config.FunctionConfig{
		"triggersyncteamplayers": {Events: []map[string]any{{"schedule": schedule}}},
		"plain":                  {},
	}}
}

const (
	liveRule = "players-v2-dev-TriggersyncteamplayersEventsRuleSche-YBgZwsOWJRE4"
	liveARN  = "arn:aws:lambda:us-east-2:1:function:players-v2-dev-triggersyncteamplayers:live"
)

func TestCheckServerlessSchedules(t *testing.T) {
	keys := []string{"plain", "triggersyncteamplayers"}
	live := scheduleRules{rules: map[string]string{liveRule: liveARN}}
	if err := CheckServerlessSchedules(context.Background(), live, scheduleService(liveRule), keys); err != nil {
		t.Fatalf("declared with ruleName: %v", err)
	}
	err := CheckServerlessSchedules(context.Background(), live, scheduleService(""), keys)
	if err == nil || !strings.Contains(err.Error(), liveRule) || !strings.Contains(err.Error(), "ruleName") {
		t.Fatalf("undeclared must fail naming the rule, got %v", err)
	}
	// A schedule declared with another ruleName does not cover the live one.
	if err := CheckServerlessSchedules(context.Background(), live, scheduleService("players-v2-dev-other-rule"), keys); err == nil {
		t.Fatal("a different ruleName must not cover the live Serverless rule")
	}
	// The same call is what plan and deploy make: the same inputs give the same error text.
	again := CheckServerlessSchedules(context.Background(), live, scheduleService(""), keys)
	if again == nil || again.Error() != err.Error() {
		t.Fatalf("plan and deploy must agree: %v vs %v", err, again)
	}
	boom := errors.New("denied")
	if err := CheckServerlessSchedules(context.Background(), scheduleRules{err: boom}, scheduleService(""), keys); !errors.Is(err, boom) {
		t.Fatalf("read errors fail closed, got %v", err)
	}
}
