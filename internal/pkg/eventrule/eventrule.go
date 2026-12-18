// Package eventrule holds the naming and adoption rules for the EventBridge and
// schedule rules of a function. The classic deployer, the plan and the
// recoverable SYNC_TRIGGERS step share it so they cannot disagree about which
// rule, target and permission belong to a function.
//
// A rule normally gets a name built by draft-deploy ("<function>-eb-<name>",
// "<function>-schedule-<name>"). An event can carry an explicit "ruleName", which
// is then the FULL rule name. That is how a rule that Serverless created
// ("<service>-<stage>-<function>-rule-<N>") is adopted in place instead of being
// replaced by a second one.
package eventrule

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	// StatementPrefix starts the Sid of the invoke permission draft-deploy adds.
	StatementPrefix = "eb-"
	// TargetSuffix ends the id of the target draft-deploy adds to a rule.
	TargetSuffix = "-target"
)

var validName = regexp.MustCompile(`^[0-9A-Za-z._-]{1,64}$`)

// EventBridgeName is the rule of an eventBridge event: the explicit name when
// there is one, else "<function>-eb-<name>".
func EventBridgeName(function, name, explicit string) string {
	if explicit != "" {
		return explicit
	}
	return fmt.Sprintf("%s-eb-%s", function, name)
}

// ScheduleName is the rule of a schedule event: the explicit name when there is
// one, else "<function>-schedule-<name>".
func ScheduleName(function, name, explicit string) string {
	if explicit != "" {
		return explicit
	}
	return fmt.Sprintf("%s-schedule-%s", function, name)
}

// ValidateExplicit checks an explicit rule name (empty is valid: no explicit name).
func ValidateExplicit(explicit string) error {
	if explicit == "" || validName.MatchString(explicit) {
		return nil
	}
	return fmt.Errorf("ruleName %q is not a valid EventBridge rule name (1-64 of letters, digits, '.', '_', '-')", explicit)
}

// BuiltByDeploy reports whether rule has the shape of a name draft-deploy builds
// for function. Only such rules are deleted when they stop being declared; a rule
// with any other name (a Serverless rule, an explicit ruleName) is never deleted
// by draft-deploy.
func BuiltByDeploy(function, rule string) bool {
	return strings.HasPrefix(rule, function+"-eb-") || strings.HasPrefix(rule, function+"-schedule-")
}

// maxTargetID is the longest target id EventBridge accepts.
const maxTargetID = 64

// TargetID is the id draft-deploy gives the target it creates on a rule: the rule
// name and TargetSuffix. A rule name of 58 characters or more (Serverless truncates
// names to 64) would make it longer than EventBridge accepts, so the rule part is
// cut to fit. Every caller must use this function, or plans show drift.
func TargetID(rule string) string {
	if len(rule)+len(TargetSuffix) <= maxTargetID {
		return rule + TargetSuffix
	}
	return rule[:maxTargetID-len(TargetSuffix)] + TargetSuffix
}

// BusName is the event bus name of an event bus given as a name or an ARN
// ("arn:aws:events:region:account:event-bus/name"). The default bus is "".
func BusName(bus string) string {
	if i := strings.LastIndex(bus, ":event-bus/"); i != -1 {
		bus = bus[i+len(":event-bus/"):]
	}
	if bus == "default" {
		return ""
	}
	return bus
}

// BusFromRuleARN is the custom bus of a rule ARN ("" for the default bus):
// arn:aws:events:r:a:rule/name (default), arn:aws:events:r:a:rule/bus/name.
func BusFromRuleARN(arn string) string {
	_, rest, ok := strings.Cut(arn, ":rule/")
	if !ok {
		return ""
	}
	if i := strings.LastIndex(rest, "/"); i != -1 {
		return rest[:i]
	}
	return ""
}

// Target is the part of an EventBridge target that adoption looks at.
type Target struct {
	ID  string
	ARN string
}

// pointsAtFunction: the target ARN is the function, qualified or not.
func pointsAtFunction(arn, function string) bool {
	_, rest, ok := strings.Cut(arn, ":function:")
	if !ok {
		rest = arn
	}
	name, _, _ := strings.Cut(rest, ":")
	return name == function
}

// PointsAtAlias: the target ARN is function:alias (a full ARN or "function:alias").
func PointsAtAlias(arn, function, alias string) bool {
	return arn == function+":"+alias || strings.HasSuffix(arn, ":function:"+function+":"+alias)
}

// PlanTargets decides the targets of one rule of function:
//
//   - keepID is the id the alias target must have. The first match wins: a target
//     that already points at function:alias (the one called "<rule>-target" wins
//     when there are several, else the first by id); then the target called
//     TargetID(rule) when it points at the same function (any qualifier); then the
//     first target of the same function by id. Adopting an id keeps it, so a target
//     Serverless created keeps its own id and PutTargets moves it to the alias in
//     place. With none, it is TargetID(rule).
//   - remove lists the other targets of the rule that point at the same function
//     (any qualifier): a second target for the same function would deliver every
//     event twice. Targets that point elsewhere are never touched.
func PlanTargets(existing []Target, rule, function, alias string) (keepID string, remove []string) {
	var aliasIDs, fnIDs []string
	for _, t := range existing {
		switch {
		case PointsAtAlias(t.ARN, function, alias):
			aliasIDs = append(aliasIDs, t.ID)
		case pointsAtFunction(t.ARN, function):
			fnIDs = append(fnIDs, t.ID)
		}
	}
	slices.Sort(aliasIDs)
	slices.Sort(fnIDs)
	own := TargetID(rule)
	switch {
	case slices.Contains(aliasIDs, own):
		keepID = own
	case len(aliasIDs) > 0:
		keepID = aliasIDs[0]
	case slices.Contains(fnIDs, own):
		keepID = own
	case len(fnIDs) > 0:
		keepID = fnIDs[0]
	default:
		keepID = own
	}
	for _, t := range existing {
		if t.ID != keepID && pointsAtFunction(t.ARN, function) {
			remove = append(remove, t.ID)
		}
	}
	slices.Sort(remove)
	return keepID, remove
}

// Statement is one statement of a Lambda resource policy.
type Statement struct {
	Sid       string                    `json:"Sid"`
	Effect    string                    `json:"Effect"`
	Principal any                       `json:"Principal"`
	Action    any                       `json:"Action"`
	Resource  any                       `json:"Resource"`
	Condition map[string]map[string]any `json:"Condition"`
}

// ParsePolicy reads the statements of a Lambda resource policy document.
func ParsePolicy(doc string) ([]Statement, error) {
	var p struct {
		Statement []Statement `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(doc), &p); err != nil {
		return nil, fmt.Errorf("the function policy does not parse")
	}
	return p.Statement, nil
}

// SourceARN is the AWS:SourceArn of the statement condition ("" when absent).
func (s Statement) SourceARN() string {
	for _, op := range []string{"ArnLike", "ArnEquals"} {
		if v, ok := s.Condition[op]["AWS:SourceArn"].(string); ok {
			return v
		}
	}
	return ""
}

// AllowsRule reports whether the statement lets events.amazonaws.com invoke
// function:alias from the rule with ARN ruleARN, whatever its Sid is. This is
// how the permission Serverless created for a rule is recognized: draft-deploy
// then adds no second one.
func (s Statement) AllowsRule(function, alias, ruleARN string) bool {
	if s.Effect != "" && s.Effect != "Allow" {
		return false
	}
	if ruleARN == "" || s.SourceARN() != ruleARN {
		return false
	}
	if !principalIsEvents(s.Principal) || !anyString(s.Action, func(a string) bool { return a == "lambda:InvokeFunction" || a == "lambda:*" || a == "*" }) {
		return false
	}
	return anyString(s.Resource, func(r string) bool { return PointsAtAlias(r, function, alias) })
}

// HasRulePermission reports whether any statement allows the rule (see AllowsRule).
func HasRulePermission(statements []Statement, function, alias, ruleARN string) bool {
	for _, s := range statements {
		if s.AllowsRule(function, alias, ruleARN) {
			return true
		}
	}
	return false
}

func principalIsEvents(p any) bool {
	const events = "events.amazonaws.com"
	switch v := p.(type) {
	case string:
		return v == events
	case map[string]any:
		return anyString(v["Service"], func(s string) bool { return s == events })
	}
	return false
}

func anyString(v any, match func(string) bool) bool {
	switch x := v.(type) {
	case string:
		return match(x)
	case []any:
		for _, item := range x {
			if anyString(item, match) {
				return true
			}
		}
	}
	return false
}
