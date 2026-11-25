package planner

import (
	"errors"
	"strings"
	"testing"
)

func doc(stmts ...map[string]any) map[string]any {
	list := make([]any, 0, len(stmts))
	for _, s := range stmts {
		list = append(list, s)
	}
	return map[string]any{"Version": "2012-10-17", "Statement": list}
}

func allow(action, resource any) map[string]any {
	return map[string]any{"Effect": "Allow", "Action": action, "Resource": resource}
}

func mustPolicy(t *testing.T, d map[string]any) IAMPolicy {
	t.Helper()
	p, err := ParseIAMPolicy(d)
	if err != nil {
		t.Fatalf("ParseIAMPolicy: %v", err)
	}
	return p
}

func check(t *testing.T, cur, want map[string]any, mut func(*IAMRuleInput)) (IAMDecision, error) {
	t.Helper()
	in := IAMRuleInput{Current: mustPolicy(t, cur), Desired: mustPolicy(t, want)}
	if mut != nil {
		mut(&in)
	}
	return CheckIAMRule(in)
}

func TestIAMChangeARNWithoutFlagFailsBeforeStart(t *testing.T) {
	t.Parallel()
	cur := doc(allow("s3:GetObject", "arn:aws:s3:::old/*"))
	want := doc(allow("s3:GetObject", "arn:aws:s3:::new/*"))
	_, err := check(t, cur, want, nil)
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
	cur := doc(allow("s3:GetObject", "a"), allow("s3:PutObject", "a"))
	want := doc(allow("s3:GetObject", "a"))
	_, err := check(t, cur, want, func(in *IAMRuleInput) {
		in.AllowRemoval, in.Reason, in.HasCodeChange = true, "cleanup", true
	})
	if !errors.Is(err, ErrIAMRemovalOnly) {
		t.Fatalf("want ErrIAMRemovalOnly, got %v", err)
	}
}

func TestIAMFlagReasonAndOnlyRemovalPasses(t *testing.T) {
	t.Parallel()
	cur := doc(allow("s3:GetObject", "a"), allow("s3:PutObject", "a"))
	want := doc(allow("s3:GetObject", "a"))
	d, err := check(t, cur, want, func(in *IAMRuleInput) {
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
	cur := doc(allow("s3:GetObject", "a"))
	want := doc()
	for _, reason := range []string{"", "   "} {
		_, err := check(t, cur, want, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason = true, reason })
		if !errors.Is(err, ErrIAMReasonRequired) {
			t.Fatalf("reason %q: got %v", reason, err)
		}
	}
}

func TestIAMFlagRejectsAddedPermissionsAndConfigChange(t *testing.T) {
	t.Parallel()
	cur := doc(allow("s3:GetObject", "a"))
	want := doc(allow("s3:GetObject", "a"), allow("s3:PutObject", "a"))
	_, err := check(t, cur, want, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason = true, "x" })
	if !errors.Is(err, ErrIAMRemovalOnly) {
		t.Fatalf("added: got %v", err)
	}
	_, err = check(t, cur, cur, func(in *IAMRuleInput) { in.AllowRemoval, in.Reason, in.HasConfigChange = true, "x", true })
	if !errors.Is(err, ErrIAMRemovalOnly) {
		t.Fatalf("config: got %v", err)
	}
}

func TestIAMNoChangeAndAdditionsPass(t *testing.T) {
	t.Parallel()
	cur := doc(allow("s3:GetObject", "a"))
	if d, err := check(t, cur, cur, nil); err != nil || len(d.Removed) != 0 {
		t.Fatalf("same: %+v %v", d, err)
	}
	want := doc(allow("s3:GetObject", "a"), allow("sqs:SendMessage", "q"))
	d, err := check(t, cur, want, func(in *IAMRuleInput) { in.HasCodeChange = true })
	if err != nil || len(d.Added) != 1 {
		t.Fatalf("add: %+v %v", d, err)
	}
}

func TestIAMShapesAndCase(t *testing.T) {
	t.Parallel()
	cur := doc(allow([]any{"S3:GetObject", "s3:PutObject"}, []any{"a", "b"}))
	// Same pairs: string vs list, split across statements, action case differs.
	want := doc(
		allow("s3:getobject", []any{"a", "b"}),
		allow("S3:PUTOBJECT", "a"),
		allow("s3:putobject", "b"),
	)
	if d, err := check(t, cur, want, nil); err != nil || len(d.Removed) != 0 {
		t.Fatalf("equal sets: %+v %v", d, err)
	}
	// Resource is case-sensitive.
	_, err := check(t, doc(allow("s3:GetObject", "arn:aws:s3:::Bucket")), doc(allow("s3:GetObject", "arn:aws:s3:::bucket")), nil)
	if !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("resource case: %v", err)
	}
}

func TestIAMWildcardsAreLiteral(t *testing.T) {
	t.Parallel()
	_, err := check(t, doc(allow("s3:GetObject", "a")), doc(allow("s3:*", "a")), nil)
	if !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("s3:GetObject -> s3:* must count as removal, got %v", err)
	}
	if _, err := check(t, doc(allow("s3:*", "*")), doc(allow("s3:*", "*")), nil); err != nil {
		t.Fatal(err)
	}
}

func TestIAMDenyStatements(t *testing.T) {
	t.Parallel()
	deny := func(a, r string) map[string]any {
		return map[string]any{"Effect": "Deny", "Action": a, "Resource": r}
	}
	base := doc(allow("s3:GetObject", "a"))
	// Adding a Deny takes a permission away: rejected.
	_, err := check(t, base, doc(allow("s3:GetObject", "a"), deny("s3:GetObject", "a")), nil)
	if !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("added deny: %v", err)
	}
	// Removing a Deny only widens access: allowed.
	if _, err := check(t, doc(allow("s3:GetObject", "a"), deny("s3:GetObject", "a")), base, nil); err != nil {
		t.Fatalf("removed deny: %v", err)
	}
	// Allow and Deny of the same pair are different pairs.
	_, err = check(t, doc(deny("s3:GetObject", "a")), doc(allow("s3:GetObject", "a")), nil)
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
	if _, err := check(t, doc(notAct("iam:*")), doc(notAct("iam:*")), nil); err != nil {
		t.Fatalf("same NotAction: %v", err)
	}
	if _, err := check(t, doc(notAct("iam:*")), doc(notAct("iam:*"), allow("s3:GetObject", "a")), nil); err != nil {
		t.Fatalf("added next to NotAction: %v", err)
	}
	if _, err := check(t, doc(notAct("iam:*")), doc(notAct("sts:*")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("changed NotAction: %v", err)
	}
	// NotAction:x is not the same as Action:x.
	if _, err := check(t, doc(allow("iam:*", "*")), doc(notAct("iam:*")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("Action->NotAction: %v", err)
	}
	// Condition is part of the pair identity.
	withCond := func(v string) map[string]any {
		s := allow("s3:GetObject", "a")
		s["Condition"] = map[string]any{"StringEquals": map[string]any{"aws:RequestedRegion": v}}
		return s
	}
	if _, err := check(t, doc(withCond("us-east-1")), doc(withCond("us-east-1")), nil); err != nil {
		t.Fatalf("same condition: %v", err)
	}
	if _, err := check(t, doc(withCond("us-east-1")), doc(withCond("eu-west-1")), nil); !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("changed condition: %v", err)
	}
	if _, err := check(t, doc(withCond("us-east-1")), doc(allow("s3:GetObject", "a")), nil); !errors.Is(err, ErrIAMRemoval) {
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
	if _, err := ParseIAMPolicy(map[string]any{"Statement": allow("a:b", "*")}); err != nil {
		t.Errorf("single statement: %v", err)
	}
}
