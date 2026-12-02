package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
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
	// (default 6; 12 for an AWS call that is throttled, see DefaultThrottleAttempts).
	// 1 means no retry. A value set here applies to every kind of failure.
	MaxAttempts int
	// Rand returns a number in [0, 1) (default math/rand/v2). Injected by tests.
	Rand func() float64
}

// Defaults of Policy.
const (
	DefaultBase        = 200 * time.Millisecond
	DefaultMax         = 20 * time.Second
	DefaultMaxAttempts = 6
	// DefaultThrottleAttempts is the attempts of an AWS call that keeps being throttled when
	// MaxAttempts is not set: the Lambda quota is shared by every deploy of the account, so a
	// throttle is worth waiting out (about a minute with the 20 s cap).
	DefaultThrottleAttempts = 12
	// maxRetryAfter bounds the wait that a Retry-After can add.
	maxRetryAfter = time.Minute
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

// RunWrite sends a DynamoDB write again, with this policy, while it fails with a transient error
// (RetryableWrite), up to MaxAttempts. op must be safe to repeat: every write of the store is, because a resend of
// a write that had landed is recognized as our own (store: own-write criterion) and reports success. When the
// attempts run out the error wraps ErrWriteRetriesExhausted and the last error. onRetry may be nil.
func (p Policy) RunWrite(ctx context.Context, clk Clock, op func() error, onRetry func(failed int, wait time.Duration, err error)) error {
	if onRetry == nil {
		onRetry = func(int, time.Duration, error) {}
	}
	return p.run(ctx, clk, op, ErrWriteRetriesExhausted, retryableWrite, onRetry)
}

// ErrRetriesExhausted is wrapped by the error of an AWS CALL that kept failing
// with throttling or a conflict until the attempts ran out. The step is FAILED,
// unless Spec.Verify finds the change applied (see the package documentation).
// The wrapped error is the last one, so its class (throttle, conflict) is what
// telemetry shows. Compare ErrWriteRetriesExhausted.
var ErrRetriesExhausted = errors.New("engine: AWS call retries exhausted")

// ErrWriteRetriesExhausted is the same for a DynamoDB WRITE: of the ledger (the
// step is NOT closed FAILED, the ledger could not be written; it stays INTENT or
// UNKNOWN and the process stops, and resume resolves it against AWS) or of any other
// row (reservation, FUNCTION rows, OP phase, close; see Policy.RunWrite).
var ErrWriteRetriesExhausted = errors.New("engine: write retries exhausted")

type exhaustedError struct {
	kind     error
	attempts int
	err      error
}

func (e *exhaustedError) Error() string {
	return fmt.Sprintf("%v after %d attempts: %v", e.kind, e.attempts, e.err)
}
func (e *exhaustedError) Unwrap() []error { return []error{e.kind, e.err} }

// attemptsFor is the attempts allowed after err: an AWS call that was throttled gets
// DefaultThrottleAttempts unless MaxAttempts says otherwise; everything else, and every
// DynamoDB write, DefaultMaxAttempts.
func (p Policy) attemptsFor(kind, err error) int {
	if p.MaxAttempts == 0 && kind == ErrRetriesExhausted && telemetry.ClassifyError(err) == telemetry.ClassThrottle {
		return DefaultThrottleAttempts
	}
	return p.attempts()
}

// delayAfter is Delay, and for an AWS call at least the Retry-After that AWS gave.
func (p Policy) delayAfter(kind error, failed int, err error) time.Duration {
	d := p.Delay(failed)
	if kind == ErrRetriesExhausted {
		if ra, ok := ratelimit.RetryAfter(err); ok {
			d = max(d, min(ra, maxRetryAfter))
		}
	}
	return d
}

// run calls op until it succeeds, fails with an error retryable does not accept,
// or the attempts run out (then *exhaustedError wrapping kind). onRetry is told, before each
// wait, which attempt failed, how long the wait is and why. A canceled context
// ends the wait with its error.
func (p Policy) run(ctx context.Context, clk Clock, op func() error, kind error, retryable func(error) bool, onRetry func(failed int, wait time.Duration, err error)) error {
	for attempt := 1; ; attempt++ {
		err := op()
		if err == nil || !retryable(err) {
			return err
		}
		if attempt >= p.attemptsFor(kind, err) {
			return &exhaustedError{kind: kind, attempts: attempt, err: err}
		}
		d := p.delayAfter(kind, attempt, err)
		if kind == ErrRetriesExhausted && !ratelimit.BudgetFrom(ctx).Take(d) {
			// The waiting budget of the call chain (the reads inside the call drew from it too) is spent.
			return &exhaustedError{kind: kind, attempts: attempt, err: err}
		}
		onRetry(attempt, d, err)
		if serr := clk.Sleep(ctx, d); serr != nil {
			return serr
		}
	}
}
