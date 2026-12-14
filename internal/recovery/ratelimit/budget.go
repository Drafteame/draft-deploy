package ratelimit

import (
	"context"
	"sync"
	"time"
)

// DefaultWaitCap is the most a retrying call may spend WAITING, summed over every layer that retries it:
// the read retries of the limiter and the retries of the engine step around them draw from the same Budget,
// so a throttle that lasts costs about this long and not 12 x 12 attempts. When the budget is spent the last
// throttle is returned as it is: the retries ran out.
const DefaultWaitCap = 3 * time.Minute

// Budget is the waiting time left for one call chain. It counts the waits the layers are about to sleep (not
// the clock), so it behaves the same with a real or an injected clock.
type Budget struct {
	mu   sync.Mutex
	left time.Duration
}

type budgetKey struct{}

// WithBudget returns ctx carrying a Budget of cap, unless it already carries one (the outermost layer sets
// it, the nested ones share it).
func WithBudget(ctx context.Context, cap time.Duration) context.Context {
	if BudgetFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, budgetKey{}, &Budget{left: cap})
}

// BudgetFrom returns the Budget of ctx, or nil.
func BudgetFrom(ctx context.Context) *Budget {
	b, _ := ctx.Value(budgetKey{}).(*Budget)
	return b
}

// Take spends d of the budget and reports whether there was that much left. A nil Budget is unlimited.
func (b *Budget) Take(d time.Duration) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if d > b.left {
		b.left = 0
		return false
	}
	b.left -= d
	return true
}

// Left is what remains.
func (b *Budget) Left() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.left
}
