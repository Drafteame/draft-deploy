package planner

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// IAM rule (SPEC "Un deploy solo agrega permisos IAM", PLAN Anexo A CH-08.2).
//
// A rollback returns to the old code, which shares the IAM role with the new
// version, so a deploy may only add permissions. The comparison is per
// (effect, action, resource, condition) pair:
//
//   - Actions compare case-insensitively (IAM actions are); resources (ARNs)
//     compare case-sensitively.
//   - Wildcards are NOT expanded. "s3:*" is the literal action "s3:*": replacing
//     s3:GetObject with s3:* removes the pair (s3:getobject, r). This can reject
//     a change that widens access; that is the conservative choice.
//   - NotAction/NotResource mean "everything except the list", so the whole
//     list is ONE token (elements lowercased for actions, deduplicated, sorted
//     and joined): growing the list narrows access. Any change to the set
//     replaces the pair, so the old Allow pair is a removal; a new Deny pair is
//     a removal too.
//   - Condition is part of the pair identity (canonical JSON; single strings
//     become one-element lists and string lists are sorted). Changing a
//     condition removes the old pair and adds a new one, so it is rejected.
//     Condition operators and keys are not normalized further.
//   - An Allow pair present in the current policy and absent in the desired one
//     is a removal. Adding a Deny pair is also a removal (it takes access away);
//     removing a Deny pair only widens access and counts as an addition.
//
// The trust policy goes through the same rule: each service in
// IAMPolicy.TrustServices is the pair (Allow, "trust", service). Taking a service
// out of TrustServices is a removal (it needs --allow-iam-removal) and a deploy
// that carries the flag cannot add one.
//
// The functions here are pure. The plan layer (another task) must fill
// IAMRuleInput.Current/Desired by merging all the statements of every policy of
// the role into one IAMPolicy (ParseIAMPolicy on each already-parsed IAM JSON
// document, then concatenating Statements), set TrustServices to the trust of
// the role (Current) and of the desired role (Desired), and set HasCodeChange
// and HasConfigChange from the plan.

var (
	// ErrIAMRemoval is returned (wrapped by *IAMRemovalError) when the deploy
	// removes permissions without --allow-iam-removal.
	ErrIAMRemoval = errors.New("iam permission removal not allowed")
	// ErrIAMReasonRequired is returned when --allow-iam-removal has no --reason.
	ErrIAMReasonRequired = errors.New("--allow-iam-removal requires --reason")
	// ErrIAMRemovalOnly is returned when --allow-iam-removal is combined with
	// anything other than removals.
	ErrIAMRemovalOnly = errors.New("--allow-iam-removal deploy may only remove permissions")
)

// IAMStatement is one IAM statement with every field already normalized to a list.
type IAMStatement struct {
	Effect       string // "Allow" or "Deny"
	Actions      []string
	NotActions   []string
	Resources    []string
	NotResources []string
	Condition    string // canonical JSON set by ParseIAMPolicy, "" when absent
}

// IAMPolicy is the IAM state of a role reduced to what the rule compares: the
// statements of its policies and the services its trust policy lets assume it.
type IAMPolicy struct {
	Statements []IAMStatement
	// TrustServices are the service principals of the trust policy
	// (resources.Role.Trust). Each one is a permission like a statement: a service
	// removed from the trust policy is a removal and one added is an addition, so
	// the trust policy cannot dodge the rule.
	TrustServices []string
	// ManagedPolicies are the ARNs of the managed policies attached to the role.
	// Each one is the pair (Allow, "managed", arn): detaching one is a removal.
	ManagedPolicies []string
}

// iamTrustAction is the Action of the pair that stands for a trust service
// (Resource is the service principal). It has no ":" so it never equals an IAM action.
const iamTrustAction = "trust"

// iamManagedAction is the Action of the pair that stands for an attached managed
// policy (Resource is its ARN). It has no ":" so it never equals an IAM action.
const iamManagedAction = "managed"

// IAMPair is one compared permission. Action is lowercased; a NotAction or
// NotResource token is prefixed with "NotAction:" / "NotResource:". A trust
// service is the pair {Allow, "trust", <service>}.
type IAMPair struct {
	Effect    string
	Action    string
	Resource  string
	Condition string // canonical JSON, "" when absent
}

func (p IAMPair) String() string {
	s := fmt.Sprintf("%s %s on %s", p.Effect, p.Action, p.Resource)
	if p.Condition != "" {
		s += " if " + p.Condition
	}
	return s
}

// IAMRuleInput is everything the rule needs.
type IAMRuleInput struct {
	Current, Desired IAMPolicy
	AllowRemoval     bool   // --allow-iam-removal
	Reason           string // --reason
	HasCodeChange    bool   // the plan updates function code
	HasConfigChange  bool   // the plan changes any configuration
}

// IAMDecision is the outcome of an accepted deploy.
type IAMDecision struct {
	Removed           []IAMPair // sorted
	Added             []IAMPair // sorted
	RemovalAuthorized bool      // removals exist and were authorized by flag + reason
}

// IAMRemovalError reports removals rejected for lack of authorization.
type IAMRemovalError struct{ Removed []IAMPair }

func (e *IAMRemovalError) Error() string {
	return fmt.Sprintf("iam: deploy removes %d permission(s): %s; a normal deploy may only add permissions; "+
		"to remove, first deploy code that no longer uses them, then run a separate deploy with "+
		"--allow-iam-removal --reason \"...\"", len(e.Removed), iamJoinPairs(e.Removed))
}

// Is makes errors.Is(err, ErrIAMRemoval) work.
func (e *IAMRemovalError) Is(target error) bool { return target == ErrIAMRemoval }

// IAMRemovalOnlyError reports what an --allow-iam-removal deploy tried besides removing.
//
// Removed carries full ARNs and conditions: do NOT forward it to telemetry;
// send only RemovalCount().
type IAMRemovalOnlyError struct {
	Removed         []IAMPair // permissions the deploy was trying to remove (sorted)
	Added           []IAMPair
	HasCodeChange   bool
	HasConfigChange bool
}

// RemovalCount is the number of permissions the rejected deploy tried to
// remove, for the plan's iam.removals count.
func (e *IAMRemovalOnlyError) RemovalCount() int { return len(e.Removed) }

func (e *IAMRemovalOnlyError) Error() string {
	var parts []string
	if e.HasCodeChange {
		parts = append(parts, "code changes")
	}
	if e.HasConfigChange {
		parts = append(parts, "configuration changes")
	}
	if len(e.Added) > 0 {
		parts = append(parts, "added permissions: "+iamJoinPairs(e.Added))
	}
	return "iam: --allow-iam-removal deploy may only remove permissions, found " + strings.Join(parts, "; ") +
		"; split them into a separate deploy"
}

// Is makes errors.Is(err, ErrIAMRemovalOnly) work.
func (e *IAMRemovalOnlyError) Is(target error) bool { return target == ErrIAMRemovalOnly }

// CheckIAMRule applies the rule. It returns an error (before any AWS call is
// made by the caller) when the deploy is not allowed:
//
//   - removals without AllowRemoval: *IAMRemovalError;
//   - AllowRemoval without a non-blank Reason: ErrIAMReasonRequired;
//   - AllowRemoval together with code/config changes or added permissions:
//     *IAMRemovalOnlyError.
//
// Without removals it passes (AllowRemoval alone, with nothing to remove, is a
// no-op that also passes as long as nothing else changes).
func CheckIAMRule(in IAMRuleInput) (IAMDecision, error) {
	cur, want := iamPairSet(in.Current), iamPairSet(in.Desired)
	var d IAMDecision
	for k, p := range cur {
		if _, ok := want[k]; !ok {
			d.Removed = append(d.Removed, p)
		}
	}
	for k, p := range want {
		if _, ok := cur[k]; !ok {
			d.Added = append(d.Added, p)
		}
	}
	// Both directions flip for Deny: a new Deny takes access away, a dropped one adds it.
	d.Removed, d.Added = iamReclassifyDeny(d.Removed, d.Added)
	iamSortPairs(d.Removed)
	iamSortPairs(d.Added)

	if !in.AllowRemoval {
		if len(d.Removed) > 0 {
			return IAMDecision{}, &IAMRemovalError{Removed: d.Removed}
		}
		return d, nil
	}
	if strings.TrimSpace(in.Reason) == "" {
		return IAMDecision{}, ErrIAMReasonRequired
	}
	if in.HasCodeChange || in.HasConfigChange || len(d.Added) > 0 {
		return IAMDecision{}, &IAMRemovalOnlyError{Removed: d.Removed, Added: d.Added, HasCodeChange: in.HasCodeChange, HasConfigChange: in.HasConfigChange}
	}
	d.RemovalAuthorized = len(d.Removed) > 0
	return d, nil
}

// iamReclassifyDeny moves Deny pairs across lists: a Deny missing in the desired
// policy is an addition of access; a Deny new in the desired policy is a removal.
func iamReclassifyDeny(removed, added []IAMPair) (rem, add []IAMPair) {
	for _, p := range removed {
		if p.Effect == "Deny" {
			add = append(add, p)
		} else {
			rem = append(rem, p)
		}
	}
	for _, p := range added {
		if p.Effect == "Deny" {
			rem = append(rem, p)
		} else {
			add = append(add, p)
		}
	}
	return rem, add
}

func iamPairSet(p IAMPolicy) map[IAMPair]IAMPair {
	out := map[IAMPair]IAMPair{}
	for _, svc := range p.TrustServices {
		pr := IAMPair{Effect: "Allow", Action: iamTrustAction, Resource: svc}
		out[pr] = pr
	}
	for _, arn := range p.ManagedPolicies {
		pr := IAMPair{Effect: "Allow", Action: iamManagedAction, Resource: arn}
		out[pr] = pr
	}
	for _, s := range p.Statements {
		acts := iamTokens(s.Actions, s.NotActions, "NotAction:", strings.ToLower)
		ress := iamTokens(s.Resources, s.NotResources, "NotResource:", func(x string) string { return x })
		for _, a := range acts {
			for _, r := range ress {
				pr := IAMPair{Effect: s.Effect, Action: a, Resource: r, Condition: s.Condition}
				out[pr] = pr
			}
		}
	}
	return out
}

// iamTokens returns one token per plain element and, when a Not list exists,
// a single token for the whole (normalized, deduplicated, sorted) list.
func iamTokens(plain, not []string, prefix string, norm func(string) string) []string {
	out := make([]string, 0, len(plain)+1)
	for _, x := range plain {
		out = append(out, norm(x))
	}
	if len(not) > 0 {
		set := make([]string, 0, len(not))
		for _, x := range not {
			set = append(set, norm(x))
		}
		sort.Strings(set)
		set = slices.Compact(set)
		out = append(out, prefix+strings.Join(set, "\x00"))
	}
	return out
}

func iamSortPairs(ps []IAMPair) {
	sort.Slice(ps, func(i, j int) bool { return ps[i].String() < ps[j].String() })
}

func iamJoinPairs(ps []IAMPair) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = p.String()
	}
	return strings.Join(s, ", ")
}

// ParseIAMPolicy normalizes an already-JSON-decoded IAM policy document
// (map[string]any, as resources.Role.Policies holds). Statement may be an
// object or a list; Action, NotAction, Resource and NotResource may be a string
// or a list of strings. A statement needs Effect Allow/Deny, one of
// Action/NotAction and one of Resource/NotResource is optional (principal-less
// resource policies are out of scope here). Principal and Sid are ignored.
// A nil document or one without Statement is an error (fail closed: an empty
// Current would make every desired permission look like an addition); an empty
// Statement list is a valid empty policy.
func ParseIAMPolicy(doc map[string]any) (IAMPolicy, error) {
	var raw []any
	switch s := doc["Statement"].(type) {
	case nil:
		return IAMPolicy{}, errors.New("iam: policy has no Statement (refusing to treat it as empty)")
	case []any:
		raw = s
	case map[string]any:
		raw = []any{s}
	default:
		return IAMPolicy{}, fmt.Errorf("iam: Statement must be an object or a list, got %T", s)
	}
	var pol IAMPolicy
	for i, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			return IAMPolicy{}, fmt.Errorf("iam: statement %d is %T, want object", i, r)
		}
		st, err := parseStatement(m)
		if err != nil {
			return IAMPolicy{}, fmt.Errorf("iam: statement %d: %w", i, err)
		}
		pol.Statements = append(pol.Statements, st)
	}
	return pol, nil
}

func parseStatement(m map[string]any) (IAMStatement, error) {
	var st IAMStatement
	eff, _ := m["Effect"].(string)
	switch {
	case strings.EqualFold(eff, "Allow"):
		st.Effect = "Allow"
	case strings.EqualFold(eff, "Deny"):
		st.Effect = "Deny"
	default:
		return st, fmt.Errorf("Effect must be Allow or Deny, got %v", m["Effect"])
	}
	var err error
	for _, f := range []struct {
		key string
		dst *[]string
	}{{"Action", &st.Actions}, {"NotAction", &st.NotActions}, {"Resource", &st.Resources}, {"NotResource", &st.NotResources}} {
		if *f.dst, err = iamStringList(m[f.key]); err != nil {
			return st, fmt.Errorf("%s: %w", f.key, err)
		}
	}
	if len(st.Actions)+len(st.NotActions) == 0 {
		return st, errors.New("needs Action or NotAction")
	}
	if len(st.Resources)+len(st.NotResources) == 0 {
		st.Resources = []string{""} // no resource: keep the pair comparable
	}
	if c, ok := m["Condition"].(map[string]any); ok {
		if len(c) > 0 {
			b, err := json.Marshal(iamNormalizeCondition(c)) // map keys are sorted
			if err != nil {
				return st, fmt.Errorf("Condition cannot be serialized: %w", err)
			}
			st.Condition = string(b)
		}
	} else if m["Condition"] != nil {
		return st, fmt.Errorf("Condition must be an object, got %T", m["Condition"])
	}
	return st, nil
}

func iamStringList(v any) ([]string, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		return []string{x}, nil
	case []string:
		return x, nil
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("list element is %T, want string", e)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("want string or list, got %T", v)
	}
}

// iamNormalizeCondition turns single strings into one-element lists and sorts
// string lists, so "x" equals ["x"] and ["a","b"] equals ["b","a"].
func iamNormalizeCondition(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = iamNormalizeCondition(e)
		}
		return out
	case string:
		return []string{x}
	case []string:
		out := slices.Clone(x)
		sort.Strings(out)
		return out
	case []any:
		strs := make([]string, 0, len(x))
		for _, e := range x {
			str, ok := e.(string)
			if !ok {
				return x
			}
			strs = append(strs, str)
		}
		sort.Strings(strs)
		return strs
	default:
		return v
	}
}
