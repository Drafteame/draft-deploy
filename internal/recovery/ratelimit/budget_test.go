package ratelimit

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
)

func TestBudgetTake(t *testing.T) {
	var none *Budget
	if !none.Take(time.Hour) {
		t.Fatal("a nil Budget is unlimited")
	}

	b := &Budget{left: 10 * time.Second}
	if !b.Take(4*time.Second) || b.Left() != 6*time.Second {
		t.Fatalf("left %s after taking 4s of 10s", b.Left())
	}
	if !b.Take(6 * time.Second) {
		t.Fatal("taking exactly what is left must succeed")
	}
	if b.Left() != 0 {
		t.Fatalf("left %s, want 0", b.Left())
	}

	b = &Budget{left: 10 * time.Second}
	if b.Take(11 * time.Second) {
		t.Fatal("taking more than is left must fail")
	}
	if b.Left() != 0 {
		t.Fatalf("a failed Take must spend what is left: left %s", b.Left())
	}
	if b.Take(time.Second) {
		t.Fatal("after the budget ran out no wait may be taken")
	}
}

func TestDefaultWaitCapIsThreeMinutes(t *testing.T) {
	if DefaultWaitCap != 3*time.Minute {
		t.Fatalf("DefaultWaitCap = %s, want 3m", DefaultWaitCap)
	}
}

// The outermost layer sets the Budget and the nested ones share it, they do not start their own.
func TestWithBudgetIsSharedByNestedLayers(t *testing.T) {
	outer := WithBudget(t.Context(), time.Minute)
	b := BudgetFrom(outer)
	if b == nil || b.Left() != time.Minute {
		t.Fatalf("budget %v", b)
	}
	inner := WithBudget(outer, time.Hour)
	if BudgetFrom(inner) != b || b.Left() != time.Minute {
		t.Fatal("a nested WithBudget must keep the budget of the outer layer")
	}
	if BudgetFrom(t.Context()) != nil {
		t.Fatal("a context without a budget has none")
	}
}

// A retrying call spends the wait it sleeps from the budget exactly: with a 30 s Retry-After on every
// answer, the 180 s of the default cap pay for 6 waits, so the call is sent 7 times (a wait that equals
// what is left is still taken).
func TestWaitCapPaysForExactlyThreeMinutesOfWaits(t *testing.T) {
	l, clk := newLimiter(t, nil)
	in := newScripted()
	for range 50 {
		in.errs["GetAlias"] = append(in.errs["GetAlias"], throttleAfter("30"))
	}
	c := Wrap(l, in, WithReadPolicy(ReadPolicy{Clock: clk, Attempts: 50}))
	if _, err := c.GetAlias(t.Context(), &lambda.GetAliasInput{}); !IsThrottle(err) {
		t.Fatalf("err = %v, want the throttle", err)
	}
	if got := in.calls["GetAlias"]; got != 7 {
		t.Fatalf("%d calls, want 7 (180 s / 30 s waits + the first call)", got)
	}
}

// Nested retry layers draw from ONE budget: a budget the outer layer already spent leaves no waiting to the
// reads inside, and a call that starts with 60 s left retries twice (30 s each) and no more.
func TestNestedRetriesShareTheBudgetOfTheCaller(t *testing.T) {
	l, clk := newLimiter(t, nil)
	in := newScripted()
	for range 50 {
		in.errs["GetAlias"] = append(in.errs["GetAlias"], throttleAfter("30"))
	}
	c := Wrap(l, in, WithReadPolicy(ReadPolicy{Clock: clk, Attempts: 50}))

	ctx := WithBudget(t.Context(), time.Minute)
	if _, err := c.GetAlias(ctx, &lambda.GetAliasInput{}); !IsThrottle(err) {
		t.Fatalf("err = %v", err)
	}
	if got := in.calls["GetAlias"]; got != 3 {
		t.Fatalf("%d calls under a 60 s budget, want 3", got)
	}
	if BudgetFrom(ctx).Left() != 0 {
		t.Fatalf("budget left %s, the reads must have spent it", BudgetFrom(ctx).Left())
	}

	// A second read of the same chain finds the budget spent: one attempt only.
	in.calls["GetAlias"] = 0
	if _, err := c.GetAlias(ctx, &lambda.GetAliasInput{}); !IsThrottle(err) || in.calls["GetAlias"] != 1 {
		t.Fatalf("err %v calls %d: a spent budget allows no retry", err, in.calls["GetAlias"])
	}
}
