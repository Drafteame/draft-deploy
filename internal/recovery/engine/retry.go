package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"
)

// Clock is the time the engine depends on: the wait between retries and the
// measurement of a wait. Tests inject one that never sleeps.
type Clock interface {
	Now() time.Time
	// Sleep waits d or until ctx ends, whichever comes first; it returns
	// ctx.Err() in the second case.
	Sleep(ctx context.Context, d time.Duration) error
}

// RealClock is the production Clock.
type RealClock struct{}

// Now implements Clock.
func (RealClock) Now() time.Time { return time.Now() }

// Sleep implements Clock.
func (RealClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Policy is the retry policy: exponential backoff with jitter, up to a limit
// (SPEC: "reintento con espera creciente, hasta un límite").
//
// After the n-th failed attempt the engine waits a delay in [c/2, c] where
// c = min(Max, Base * 2^(n-1)) ("equal jitter": the delay always grows with n
// until the cap, and two processes that failed together do not retry together).
type Policy struct {
	// Base is the ceiling of the first wait (default 200 ms).
	Base time.Duration
	// Max caps every wait (default 20 s).
	Max time.Duration
	// MaxAttempts is the total number of attempts, the first one included
	// (default 6). 1 means no retry.
	MaxAttempts int
	// Rand returns a number in [0, 1) (default math/rand/v2). Injected by tests.
	Rand func() float64
}

// Defaults of Policy.
const (
	DefaultBase        = 200 * time.Millisecond
	DefaultMax         = 20 * time.Second
	DefaultMaxAttempts = 6
)

func (p Policy) base() time.Duration {
	if p.Base > 0 {
		return p.Base
	}
	return DefaultBase
}

func (p Policy) maxDelay() time.Duration {
	if p.Max > 0 {
		return p.Max
	}
	return DefaultMax
}

func (p Policy) attempts() int {
	if p.MaxAttempts > 0 {
		return p.MaxAttempts
	}
	return DefaultMaxAttempts
}

func (p Policy) rnd() float64 {
	if p.Rand != nil {
		return min(max(p.Rand(), 0), 0.999999999)
	}
	return rand.Float64() //nolint:gosec // jitter, not a secret
}

// Delay is the wait after the failedAttempt-th failed attempt (1 for the first).
func (p Policy) Delay(failedAttempt int) time.Duration {
	ceil := p.base()
	limit := p.maxDelay()
	for i := 1; i < failedAttempt && ceil < limit; i++ {
		ceil *= 2 // stops at limit before it can overflow
	}
	ceil = min(ceil, limit)
	half := ceil / 2
	return half + time.Duration(p.rnd()*float64(ceil-half))
}

// ErrRetriesExhausted is wrapped by the error of an operation that kept failing
// with a retryable error until the attempts ran out. The wrapped error is the
// last one, so its class (throttle, conflict...) is what telemetry shows.
var ErrRetriesExhausted = errors.New("engine: retries exhausted")

type exhaustedError struct {
	attempts int
	err      error
}

func (e *exhaustedError) Error() string {
	return fmt.Sprintf("%v after %d attempts: %v", ErrRetriesExhausted, e.attempts, e.err)
}
func (e *exhaustedError) Unwrap() []error { return []error{ErrRetriesExhausted, e.err} }

// run calls op until it succeeds, fails with an error retryable does not accept,
// or the attempts run out (then *exhaustedError). onRetry is told, before each
// wait, which attempt failed, how long the wait is and why. A canceled context
// ends the wait with its error.
func (p Policy) run(ctx context.Context, clk Clock, op func() error, retryable func(error) bool, onRetry func(failed int, wait time.Duration, err error)) error {
	limit := p.attempts()
	for attempt := 1; ; attempt++ {
		err := op()
		if err == nil || !retryable(err) {
			return err
		}
		if attempt >= limit {
			return &exhaustedError{attempts: attempt, err: err}
		}
		d := p.Delay(attempt)
		onRetry(attempt, d, err)
		if serr := clk.Sleep(ctx, d); serr != nil {
			return serr
		}
	}
}
