package ratelimit

import (
	"context"
	"sync"
	"time"
)

// Shared is a quota bucket that several processes of one release share, so the
// AIMD limiter of each process sees the calls of the others. Only the control
// plane class is shared: GetFunction and GetPolicy have their own quotas and stay
// local.
//
// Take returns how long the caller must wait before it sends its call. Pause
// records that AWS asked the class to hold until the given time (Retry-After).
// A Shared that fails must not block a deploy: the limiter falls back to its
// local bucket for that call (see Limiter.Acquire).
type Shared interface {
	Take(ctx context.Context, c Class) (time.Duration, error)
	Pause(ctx context.Context, c Class, until time.Time) error
}

// MemShared is an in-process Shared with a token bucket. It is the reference
// implementation used by the tests and by the contention harness; the production
// one stores the same state in a DynamoDB table of its own (not the ledger table).
type MemShared struct {
	clk   Clock
	rate  float64 // tokens per second
	burst float64

	mu     sync.Mutex
	tokens float64
	last   time.Time
	hold   time.Time
}

// NewMemShared builds a bucket with the given refill rate (req/s) and burst.
func NewMemShared(clk Clock, rate, burst float64) *MemShared {
	return &MemShared{clk: clk, rate: rate, burst: burst, tokens: burst, last: clk.Now()}
}

// Take implements Shared. It spends one token now or reserves the next one, and
// returns the wait until that token exists.
func (m *MemShared) Take(ctx context.Context, c Class) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if c != ClassControl {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clk.Now()
	if dt := now.Sub(m.last); dt > 0 {
		m.tokens = min(m.burst, m.tokens+dt.Seconds()*m.rate)
		m.last = now
	}
	var wait time.Duration
	if m.hold.After(now) {
		wait = m.hold.Sub(now)
	}
	m.tokens--
	if m.tokens < 0 && m.rate > 0 {
		wait = max(wait, time.Duration(-m.tokens/m.rate*float64(time.Second)))
	}
	return wait, nil
}

// Pause implements Shared.
func (m *MemShared) Pause(ctx context.Context, c Class, until time.Time) error {
	if c != ClassControl {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if until.After(m.hold) {
		m.hold = until
	}
	return nil
}
