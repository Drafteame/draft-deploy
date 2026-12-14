package eventrule

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/smithy-go"
)

// serverlessRuleNameKeep is how many leading characters of a Serverless schedule rule
// name are deterministic. CloudFormation names the rule "<stack>-<LogicalId>-<12 random>"
// and cuts the whole name to 64 characters, so the stack and the logical id are cut at 51.
const serverlessRuleNameKeep = 51

// RecoveryPolicy is the CI policy that has to allow the reads of the guard.
const RecoveryPolicy = "DraftDeployRecovery"

// MissingPermissionError says which EventBridge read the credentials are not allowed to make.
// The check fails: nothing is assumed about rules that could not be read.
type MissingPermissionError struct {
	Action string
	Err    error
}

func (e *MissingPermissionError) Error() string {
	return fmt.Sprintf("the check of the Serverless schedule rules needs %s and the credentials are denied: add it to the %s policy: %v", e.Action, RecoveryPolicy, e.Err)
}

func (e *MissingPermissionError) Unwrap() error { return e.Err }

// accessDenied wraps err as a *MissingPermissionError when the API denied the call.
func accessDenied(action string, err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		if code := apiErr.ErrorCode(); code == "AccessDeniedException" || code == "AccessDenied" {
			return &MissingPermissionError{Action: action, Err: err}
		}
	}
	return err
}

// maxRulePages caps the pages read while listing rules.
const maxRulePages = 200

// RuleAPI is the EventBridge read surface of the guard (*eventbridge.Client satisfies it).
type RuleAPI interface {
	ListRules(ctx context.Context, in *eventbridge.ListRulesInput, opts ...func(*eventbridge.Options)) (*eventbridge.ListRulesOutput, error)
	ListTargetsByRule(ctx context.Context, in *eventbridge.ListTargetsByRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error)
}

// ServerlessScheduleFunction is one function the guard checks: its key in service.pkl, its
// AWS name and the rule names its schedule events declare (an explicit ruleName or the built name).
type ServerlessScheduleFunction struct {
	Key      string
	AWSName  string
	Declared map[string]bool
}

// UndeclaredRule is a live rule Serverless created for a function that no event declares.
type UndeclaredRule struct {
	Function string
	Rule     string
}

// UndeclaredRulesError lists every live Serverless schedule rule that is left undeclared.
type UndeclaredRulesError struct{ Rules []UndeclaredRule }

func (e *UndeclaredRulesError) Error() string {
	var b strings.Builder
	b.WriteString("live schedule rules created by Serverless are not declared:")
	for _, r := range e.Rules {
		fmt.Fprintf(&b, "\n  - rule %s sends events to %s: declare it with `ruleName = %q` in a schedule event of that function, or a second schedule would run next to it", r.Rule, r.Function, r.Rule)
	}
	return b.String()
}

// NormalizeFunctionKey is the logical id Serverless gives a function key: the first
// letter upper case, "-" as "Dash" and "_" as "Underscore".
func NormalizeFunctionKey(key string) string {
	key = strings.ReplaceAll(key, "-", "Dash")
	key = strings.ReplaceAll(key, "_", "Underscore")
	r := []rune(key)
	if len(r) > 0 {
		r[0] = unicode.ToUpper(r[0])
	}
	return string(r)
}

// ServerlessSchedulePrefix is the deterministic start of the name of every schedule rule
// Serverless creates for a function: "<service>-<stage>-<Function>EventsRuleSchedule",
// cut at 51 characters like CloudFormation cuts it.
func ServerlessSchedulePrefix(service, stage, key string) string {
	prefix := service + "-" + stage + "-" + NormalizeFunctionKey(key) + "EventsRuleSchedule"
	if len(prefix) > serverlessRuleNameKeep {
		prefix = prefix[:serverlessRuleNameKeep]
	}
	return prefix
}

// CheckUndeclaredServerlessSchedules is the guard shared by plan and deploy. For each
// function, every live rule on the default bus whose name starts with the Serverless
// pattern AND that has a target pointing at the function (or one of its aliases) must be
// declared by name in a schedule event of that function. All the undeclared ones are
// returned in one *UndeclaredRulesError. Any read failure fails the check: nothing is
// assumed about a rule that could not be read.
func CheckUndeclaredServerlessSchedules(ctx context.Context, api RuleAPI, service, stage string, fns []ServerlessScheduleFunction) error {
	if len(fns) == 0 {
		return nil
	}
	rules, err := listRuleNames(ctx, api, service+"-"+stage+"-")
	if err != nil {
		return fmt.Errorf("listing EventBridge rules to check the Serverless schedule rules: %w", err)
	}
	targets := map[string][]string{} // rule name -> target ARNs, read at most once
	var out UndeclaredRulesError
	for _, fn := range fns {
		prefix := ServerlessSchedulePrefix(service, stage, fn.Key)
		for _, rule := range rules {
			if !strings.HasPrefix(rule, prefix) || fn.Declared[rule] {
				continue
			}
			arns, ok := targets[rule]
			if !ok {
				if arns, err = listTargetARNs(ctx, api, rule); err != nil {
					return fmt.Errorf("listing targets of rule %s to check the Serverless schedule rules: %w", rule, err)
				}
				targets[rule] = arns
			}
			for _, arn := range arns {
				if pointsAtFunction(arn, fn.AWSName) {
					out.Rules = append(out.Rules, UndeclaredRule{Function: fn.AWSName, Rule: rule})
					break
				}
			}
		}
	}
	if len(out.Rules) == 0 {
		return nil
	}
	sort.Slice(out.Rules, func(i, j int) bool {
		if out.Rules[i].Function != out.Rules[j].Function {
			return out.Rules[i].Function < out.Rules[j].Function
		}
		return out.Rules[i].Rule < out.Rules[j].Rule
	})
	return &out
}

func listRuleNames(ctx context.Context, api RuleAPI, prefix string) ([]string, error) {
	var names []string
	var token *string
	for page := 0; page < maxRulePages; page++ {
		out, err := api.ListRules(ctx, &eventbridge.ListRulesInput{NamePrefix: aws.String(prefix), NextToken: token})
		if err != nil {
			return nil, accessDenied("events:ListRules", err)
		}
		for _, r := range out.Rules {
			names = append(names, aws.ToString(r.Name))
		}
		if aws.ToString(out.NextToken) == "" {
			return names, nil
		}
		token = out.NextToken
	}
	return nil, fmt.Errorf("more than %d pages of rules", maxRulePages)
}

func listTargetARNs(ctx context.Context, api RuleAPI, rule string) ([]string, error) {
	var arns []string
	var token *string
	for page := 0; page < maxRulePages; page++ {
		out, err := api.ListTargetsByRule(ctx, &eventbridge.ListTargetsByRuleInput{Rule: aws.String(rule), NextToken: token})
		if err != nil {
			return nil, accessDenied("events:ListTargetsByRule", err)
		}
		for _, t := range out.Targets {
			arns = append(arns, aws.ToString(t.Arn))
		}
		if aws.ToString(out.NextToken) == "" {
			return arns, nil
		}
		token = out.NextToken
	}
	return nil, fmt.Errorf("more than %d pages of targets of rule %s", maxRulePages, rule)
}
