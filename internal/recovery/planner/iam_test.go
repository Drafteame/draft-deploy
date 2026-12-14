package planner

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func iamDoc(stmts ...map[string]any) map[string]any {
	list := make([]any, 0, len(stmts))
	for _, s := range stmts {
		list = append(list, s)
	}
	return map[string]any{"Version": "2012-10-17", "Statement": list}
}

func iamAllow(action, resource any) map[string]any {
	return map[string]any{"Effect": "Allow", "Action": action, "Resource": resource}
}

func iamMustPolicy(t *testing.T, d map[string]any) IAMPolicy {
	t.Helper()
	p, err := ParseIAMPolicy(d)
	if err != nil {
		t.Fatalf("ParseIAMPolicy: %v", err)
	}
	return p
}

func iamCheck(t *testing.T, cur, want map[string]any, mut func(*IAMRuleInput)) (IAMDecision, error) {
	t.Helper()
	in := IAMRuleInput{Current: iamMustPolicy(t, cur), Desired: iamMustPolicy(t, want)}
	if mut != nil {
		mut(&in)
	}
	return CheckIAMRule(in)
}

func TestIAMChangeARNWithoutFlagFailsBeforeStart(t *testing.T) {
	t.Parallel()
	cur := iamDoc(iamAllow("s3:GetObject", "arn:aws:s3:::old/*"))
	want := iamDoc(iamAllow("s3:GetObject", "arn:aws:s3:::new/*"))
	_, err := iamCheck(t, cur, want, nil)
	var rerr *IAMRemovalError
	if !errors.As(err, &rerr) {
		t.Fatalf("want *IAMRemovalError, got %v", err)
	}
	if !errors.Is(err, ErrIAMRemoval) {
		t.Fatal("want errors.Is ErrIAMRemoval")
	}
	if len(rerr.Removed) != 1 || rerr.Removed[0].Resource != "arn:aws:s3:::old/*" {
		t.Fatalf("removed = %+v", rerr.Removed)
	}
	for _, s := range []string{"s3:getobject", "arn:aws:s3:::old/*", "--allow-iam-removal", "--reason"} {
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(s)) {
			t.Errorf("message %q lacks %q", err.Error(), s)
		}
	}
}

func TestIAMFlagWithCodeChangeFails(t *testing.T) {
	t.Parallel()
	cur := iamDoc(iamAllow("s3:GetObject", "a"), iamAllow("s3:PutObject", "a"))
	want := iamDoc(iamAllow("s3:GetObject", "a"))
	_, err := iamCheck(t, cur, want, func(in *IAMRuleInput) {
		in.AllowRemoval, in.Reason, in.HasCodeChange = true, "cleanup", true
	})
	if !errors.Is(err, ErrIAMRemovalOnly) {
		t.Fatalf("want ErrIAMRemovalOnly, got %v", err)
	}
}

func TestIAMFlagReasonAndOnlyRemovalPasses(t *testing.T) {
	t.Parallel()
	cur := iamDoc(iamAllow("s3:GetObject", "a"), iamAllow("s3:PutObject", "a"))
	want := iamDoc(iamAllow("s3:GetObject", "a"))
	d, err := iamCheck(t, cur, want, func(in *IAMRuleInput) {
		in.AllowRemoval, in.Reason = true, "cleanup"
	})
	if err != nil {
		t.Fatal(err)
	}
	if !d.RemovalAuthorized || len(d.Removed) != 1 || d.Removed[0].Action != "s3:putobject" {
		t.Fatalf("decision = %+v", d)
	}
}

func TestIAMFlagWithoutReasonFails(t *testing.T) {
	t.Parallel()
	cur := iamDoc(iamAllow("s3:GetObject", "a"))
	want := iamDoc()
	for _, reason := range []string{"", "   "} {
		_, err := iamCheck(t, cur, want, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason = true, reason })
		if !errors.Is(err, ErrIAMReasonRequired) {
			t.Fatalf("reason %q: got %v", reason, err)
		}
	}
}

func TestIAMFlagRejectsAddedPermissionsAndConfigChange(t *testing.T) {
	t.Parallel()
	cur := iamDoc(iamAllow("s3:GetObject", "a"))
	want := iamDoc(iamAllow("s3:GetObject", "a"), iamAllow("s3:PutObject", "a"))
	_, err := iamCheck(t, cur, want, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason = true, "x" })
	if !errors.Is(err, ErrIAMRemovalOnly) {
		t.Fatalf("added: got %v", err)
	}
	_, err = iamCheck(t, cur, cur, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason, in.HasConfigChange = true, "x", true })
	if !errors.Is(err, ErrIAMRemovalOnly) {
		t.Fatalf("config: got %v", err)
	}
}

func TestIAMNoChangeAndAdditionsPass(t *testing.T) {
	t.Parallel()
	cur := iamDoc(iamAllow("s3:GetObject", "a"))
	if d, err := iamCheck(t, cur, cur, nil); err != nil || len(d.Removed) != 0 {
		t.Fatalf("same: %+v %v", d, err)
	}
	want := iamDoc(iamAllow("s3:GetObject", "a"), iamAllow("sqs:SendMessage", "q"))
	d, err := iamCheck(t, cur, want, func(in *IAMRuleInput) { in.HasCodeChange = true })
	if err != nil || len(d.Added) != 1 {
		t.Fatalf("add: %+v %v", d, err)
	}
}

func TestIAMShapesAndCase(t *testing.T) {
	t.Parallel()
	cur := iamDoc(iamAllow([]any{"S3:GetObject", "s3:PutObject"}, []any{"a", "b"}))
	// Same pairs: string vs list, split across statements, action case differs.
	want := iamDoc(
		iamAllow("s3:getobject", []any{"a", "b"}),
		iamAllow("S3:PUTOBJECT", "a"),
		iamAllow("s3:putobject", "b"),
	)
	if d, err := iamCheck(t, cur, want, nil); err != nil || len(d.Removed) != 0 {
		t.Fatalf("equal sets: %+v %v", d, err)
	}
	// Resource is case-sensitive.
	_, err := iamCheck(t, iamDoc(iamAllow("s3:GetObject", "arn:aws:s3:::Bucket")), iamDoc(iamAllow("s3:GetObject", "arn:aws:s3:::bucket")), nil)
	if !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("resource case: %v", err)
	}
}

func TestIAMWildcardsAreLiteral(t *testing.T) {
	t.Parallel()
	_, err := iamCheck(t, iamDoc(iamAllow("s3:GetObject", "a")), iamDoc(iamAllow("s3:*", "a")), nil)
	if !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("s3:GetObject -> s3:* must count as removal, got %v", err)
	}
	if _, err := iamCheck(t, iamDoc(iamAllow("s3:*", "*")), iamDoc(iamAllow("s3:*", "*")), nil); err != nil {
		t.Fatal(err)
	}
}

func TestIAMDenyStatements(t *testing.T) {
	t.Parallel()
	deny := func(a, r string) map[string]any {
		return map[string]any{"Effect": "Deny", "Action": a, "Resource": r}
	}
	base := iamDoc(iamAllow("s3:GetObject", "a"))
	// Adding a Deny takes a permission away: rejected.
	_, err := iamCheck(t, base, iamDoc(iamAllow("s3:GetObject", "a"), deny("s3:GetObject", "a")), nil)
	if !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("added deny: %v", err)
	}
	// Removing a Deny only widens access: allowed.
	if _, err := iamCheck(t, iamDoc(iamAllow("s3:GetObject", "a"), deny("s3:GetObject", "a")), base, nil); err != nil {
		t.Fatalf("removed deny: %v", err)
	}
	// Allow and Deny of the same pair are different pairs.
	_, err = iamCheck(t, iamDoc(deny("s3:GetObject", "a")), iamDoc(iamAllow("s3:GetObject", "a")), nil)
	if err != nil {
		t.Fatalf("deny->allow: %v", err)
	}
}

func TestIAMNotActionAndConditionAreConservative(t *testing.T) {
	t.Parallel()
	notAct := func(a string) map[string]any {
		return map[string]any{"Effect": "Allow", "NotAction": a, "Resource": "*"}
	}
	// Any change in NotAction is a removal; unchanged passes.
	if _, err := iamCheck(t, iamDoc(notAct("iam:*")), iamDoc(notAct("iam:*")), nil); err != nil {
		t.Fatalf("same NotAction: %v", err)
	}
	if _, err := iamCheck(t, iamDoc(notAct("iam:*")), iamDoc(notAct("iam:*"), iamAllow("s3:GetObject", "a")), nil); err != nil {
		t.Fatalf("added next to NotAction: %v", err)
	}
	if _, err := iamCheck(t, iamDoc(notAct("iam:*")), iamDoc(notAct("sts:*")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("changed NotAction: %v", err)
	}
	// NotAction:x is not the same as Action:x.
	if _, err := iamCheck(t, iamDoc(iamAllow("iam:*", "*")), iamDoc(notAct("iam:*")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("Action->NotAction: %v", err)
	}
	// Condition is part of the pair identity.
	withCond := func(v string) map[string]any {
		s := iamAllow("s3:GetObject", "a")
		s["Condition"] = map[string]any{"StringEquals": map[string]any{"aws:RequestedRegion": v}}
		return s
	}
	if _, err := iamCheck(t, iamDoc(withCond("us-east-1")), iamDoc(withCond("us-east-1")), nil); err != nil {
		t.Fatalf("same condition: %v", err)
	}
	if _, err := iamCheck(t, iamDoc(withCond("us-east-1")), iamDoc(withCond("eu-west-1")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("changed condition: %v", err)
	}
	if _, err := iamCheck(t, iamDoc(withCond("us-east-1")), iamDoc(iamAllow("s3:GetObject", "a")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("dropped condition: %v", err)
	}
}

func TestParseIAMPolicyErrors(t *testing.T) {
	t.Parallel()
	bad := []map[string]any{
		{"Statement": "x"},
		{"Statement": []any{map[string]any{"Effect": "Maybe", "Action": "a", "Resource": "b"}}},
		{"Statement": []any{map[string]any{"Effect": "Allow", "Action": 3, "Resource": "b"}}},
		{"Statement": []any{map[string]any{"Effect": "Allow", "Resource": "b"}}},
	}
	for i, d := range bad {
		if _, err := ParseIAMPolicy(d); err == nil {
			t.Errorf("case %d: want error", i)
		}
	}
	// Single-object Statement is valid IAM.
	if _, err := ParseIAMPolicy(map[string]any{"Statement": iamAllow("a:b", "*")}); err != nil {
		t.Errorf("single statement: %v", err)
	}
}

func TestIAMNotListsAreSingleSetBlocker(t *testing.T) {
	t.Parallel()
	notAct := func(effect string, a ...any) map[string]any {
		return map[string]any{"Effect": effect, "NotAction": a, "Resource": "*"}
	}
	// Allow NotAction: growing the exclusion list narrows access.
	if _, err := iamCheck(t, iamDoc(notAct("Allow", "iam:*")), iamDoc(notAct("Allow", "iam:*", "s3:*")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("Allow NotAction grown: %v", err)
	}
	// Same set in another order and case passes.
	if _, err := iamCheck(t, iamDoc(notAct("Allow", "iam:*", "S3:*")), iamDoc(notAct("Allow", "s3:*", "IAM:*")), nil); err != nil {
		t.Fatalf("Allow NotAction reordered: %v", err)
	}
	// Allow with NotResource: growing the list narrows access.
	nr := func(r ...any) map[string]any {
		return map[string]any{"Effect": "Allow", "Action": "s3:GetObject", "NotResource": r}
	}
	if _, err := iamCheck(t, iamDoc(nr("a")), iamDoc(nr("a", "b")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("NotResource grown: %v", err)
	}
	// Deny NotAction [a:x,b:y] -> [a:x] widens the deny (narrows access).
	if _, err := iamCheck(t, iamDoc(notAct("Deny", "a:x", "b:y")), iamDoc(notAct("Deny", "a:x")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("Deny NotAction shrunk: %v", err)
	}
}

func TestIAMConditionValuesNormalized(t *testing.T) {
	t.Parallel()
	c := func(v any) map[string]any {
		s := iamAllow("s3:GetObject", "a")
		s["Condition"] = map[string]any{"StringEquals": map[string]any{"k": v}}
		return s
	}
	if _, err := iamCheck(t, iamDoc(c("x")), iamDoc(c([]any{"x"})), nil); err != nil {
		t.Fatalf("string vs list: %v", err)
	}
	if _, err := iamCheck(t, iamDoc(c([]any{"a", "b"})), iamDoc(c([]any{"b", "a"})), nil); err != nil {
		t.Fatalf("list order: %v", err)
	}
}

func TestParseIAMPolicyUnserializableConditionFails(t *testing.T) {
	t.Parallel()
	s := iamAllow("a:b", "*")
	s["Condition"] = map[string]any{"StringEquals": map[string]any{"k": make(chan int)}}
	if _, err := ParseIAMPolicy(iamDoc(s)); err == nil {
		t.Fatal("want error for unserializable Condition")
	}
}

func TestParseIAMPolicyMissingStatementFailsClosed(t *testing.T) {
	t.Parallel()
	if _, err := ParseIAMPolicy(nil); err == nil {
		t.Error("nil doc: want error")
	}
	if _, err := ParseIAMPolicy(map[string]any{"Version": "2012-10-17"}); err == nil {
		t.Error("no Statement: want error")
	}
	if _, err := ParseIAMPolicy(map[string]any{"Statement": []any{}}); err != nil {
		t.Errorf("empty Statement list is a valid empty policy: %v", err)
	}
}

func TestParseIAMPolicyMoreErrors(t *testing.T) {
	t.Parallel()
	bad := []map[string]any{
		{"Statement": []any{map[string]any{"Effect": "Allow", "Action": "a:b", "Resource": "*", "Condition": "x"}}},
		{"Statement": []any{map[string]any{"Effect": 1, "Action": "a:b", "Resource": "*"}}},
		{"Statement": []any{"nope"}},
	}
	for i, d := range bad {
		if _, err := ParseIAMPolicy(d); err == nil {
			t.Errorf("case %d: want error", i)
		}
	}
}

func TestIAMFlagWithConfigChangeAndRealRemovalFails(t *testing.T) {
	t.Parallel()
	cur := iamDoc(iamAllow("s3:GetObject", "a"), iamAllow("s3:PutObject", "a"))
	want := iamDoc(iamAllow("s3:GetObject", "a"))
	_, err := iamCheck(t, cur, want, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason, in.HasConfigChange = true, "x", true })
	if !errors.Is(err, ErrIAMRemovalOnly) {
		t.Fatalf("got %v", err)
	}
}

func TestIAMFlagWithDenyAndNoOp(t *testing.T) {
	t.Parallel()
	deny := map[string]any{"Effect": "Deny", "Action": "s3:GetObject", "Resource": "a"}
	base := iamDoc(iamAllow("s3:GetObject", "a"))
	// A new Deny is a removal: authorized with flag + reason.
	d, err := iamCheck(t, base, iamDoc(iamAllow("s3:GetObject", "a"), deny), func(in *IAMRuleInput) { in.AllowRemoval, in.Reason = true, "x" })
	if err != nil || !d.RemovalAuthorized || len(d.Removed) != 1 || d.Removed[0].Effect != "Deny" {
		t.Fatalf("new deny: %+v %v", d, err)
	}
	// Dropping a Deny is an addition: rejected under the flag.
	if _, err := iamCheck(t, iamDoc(iamAllow("s3:GetObject", "a"), deny), base, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason = true, "x" }); !errors.Is(err, ErrIAMRemovalOnly) {
		t.Fatalf("dropped deny under flag: %v", err)
	}
	// Flag with nothing to remove and nothing else: passes, not authorized.
	d, err = iamCheck(t, base, base, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason = true, "x" })
	if err != nil || d.RemovalAuthorized {
		t.Fatalf("no-op: %+v %v", d, err)
	}
}

func TestIAMPairString(t *testing.T) {
	t.Parallel()
	p := IAMPair{Effect: "Allow", Action: "s3:getobject", Resource: "a"}
	if got := p.String(); got != "Allow s3:getobject on a" {
		t.Fatalf("got %q", got)
	}
	p.Condition = `{"k":["v"]}`
	if got := p.String(); got != `Allow s3:getobject on a if {"k":["v"]}` {
		t.Fatalf("got %q", got)
	}
}

func TestIAMRemovalOnlyErrorCarriesRemovals(t *testing.T) {
	t.Parallel()
	cur := iamDoc(iamAllow("s3:GetObject", "a"), iamAllow("s3:PutObject", "a"))
	want := iamDoc(iamAllow("s3:GetObject", "a"))
	_, err := iamCheck(t, cur, want, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason, in.HasCodeChange = true, "x", true })
	var oerr *IAMRemovalOnlyError
	if !errors.As(err, &oerr) {
		t.Fatalf("got %v", err)
	}
	if oerr.RemovalCount() != 1 || len(oerr.Removed) != 1 || oerr.Removed[0].Action != "s3:putobject" {
		t.Fatalf("removed = %+v", oerr.Removed)
	}
}

func TestIAMRemovalOnlyErrorRemovedExactAndSorted(t *testing.T) {
	t.Parallel()
	// Removals given out of order, plus a new Deny (reclassified as a removal).
	cur := iamDoc(
		iamAllow("s3:PutObject", "z"),
		iamAllow("s3:GetObject", "m"),
		iamAllow("s3:DeleteObject", "a"),
		iamAllow("sqs:SendMessage", "q"),
	)
	deny := map[string]any{"Effect": "Deny", "Action": "sqs:SendMessage", "Resource": "q"}
	want := iamDoc(iamAllow("sqs:SendMessage", "q"), deny)
	_, err := iamCheck(t, cur, want, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason, in.HasCodeChange = true, "x", true })
	var oerr *IAMRemovalOnlyError
	if !errors.As(err, &oerr) {
		t.Fatalf("got %v", err)
	}
	wantRemoved := []IAMPair{
		{Effect: "Allow", Action: "s3:deleteobject", Resource: "a"},
		{Effect: "Allow", Action: "s3:getobject", Resource: "m"},
		{Effect: "Allow", Action: "s3:putobject", Resource: "z"},
		{Effect: "Deny", Action: "sqs:sendmessage", Resource: "q"},
	}
	if !reflect.DeepEqual(oerr.Removed, wantRemoved) {
		t.Fatalf("Removed = %+v, want %+v", oerr.Removed, wantRemoved)
	}
	if oerr.RemovalCount() != 4 {
		t.Fatalf("RemovalCount = %d", oerr.RemovalCount())
	}
}

// The trust services of the role are compared like statements: one that leaves is a removal, one that
// arrives is an addition, and with --allow-iam-removal an addition is refused.
func TestCheckIAMRuleTrustServices(t *testing.T) {
	policy := IAMPolicy{Statements: []IAMStatement{{Effect: "Allow", Actions: []string{"s3:GetObject"}, Resources: []string{"*"}}}}
	with := func(svcs ...string) IAMPolicy { p := policy; p.TrustServices = svcs; return p }
	const a, b = "lambda.amazonaws.com", "edgelambda.amazonaws.com"

	_, err := CheckIAMRule(IAMRuleInput{Current: with(a, b), Desired: with(a)})
	var rem *IAMRemovalError
	if !errors.As(err, &rem) || len(rem.Removed) != 1 || rem.Removed[0].Resource != b {
		t.Fatalf("removing %s: err = %v", b, err)
	}
	d, err := CheckIAMRule(IAMRuleInput{Current: with(a, b), Desired: with(a), AllowRemoval: true, Reason: "retire it"})
	if err != nil || !d.RemovalAuthorized || len(d.Removed) != 1 {
		t.Fatalf("flagged removal: %+v, %v", d, err)
	}
	if _, err = CheckIAMRule(IAMRuleInput{Current: with(a), Desired: with(a, b), AllowRemoval: true, Reason: "x"}); !errors.Is(err, ErrIAMRemovalOnly) {
		t.Fatalf("flagged addition: err = %v", err)
	}
	if d, err = CheckIAMRule(IAMRuleInput{Current: with(a), Desired: with(a, b)}); err != nil || len(d.Added) != 1 {
		t.Fatalf("plain addition: %+v, %v", d, err)
	}
	if _, err = CheckIAMRule(IAMRuleInput{Current: with(a, b), Desired: with(b, a)}); err != nil {
		t.Fatalf("same set in another order: %v", err)
	}
}
