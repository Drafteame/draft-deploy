// Package ratelimit is the client-side rate limiter of the Lambda control plane.
//
// The Lambda API quota is per ACCOUNT and region, not per process (measured in
// dev, see docs/recovery/RATE-LIMIT.md): the control plane (everything except
// invocation, GetFunction and GetPolicy) allows 15 req/s across all its APIs and
// cannot be raised; GetFunction allows 100 req/s and GetPolicy 15 req/s. A release
// runs many deploy processes (one CI job per service, 30 at a time) that cannot
// see each other, so each process limits itself with an ADAPTIVE limiter (AIMD):
//
//   - It starts at R0 = clamp(quota / parallelDeploys, floor, cap): its fair share
//     of the quota when the CI says how many deploys run at once.
//   - Additive increase: every IncreaseEvery without a throttle (and with the
//     limiter actually in use) the rate grows by Step, up to the cap. This is how a
//     process takes the share the finished ones leave.
//   - Multiplicative decrease: the FIRST throttle of a congestion event halves the
//     rate (never below the floor). Throttles of calls sent before that decrease
//     belong to the same event and do not halve it again.
//   - Retry-After (TooManyRequestsException.RetryAfterSeconds or the HTTP header)
//     pauses the whole class until it expires.
//
// There is one bucket per quota class (Class): control plane, GetFunction and
// GetPolicy, each with its own quota, floor, cap and step. Invocations are data
// plane and are not limited.
//
// The limiter does not retry: it paces calls and learns from the answers. The
// engine's retry policy retries a throttled call and the retry goes through the
// limiter again, which by then has a lower rate and, if AWS said so, a pause.
// The decorators of wrap.go put it in front of EVERY Lambda call of the process.
//
// All time comes from Clock, so tests drive it without sleeping. The limiter
// never sleeps while it holds its lock.
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

// Clock is the time the limiter depends on. It has the method set of
// engine.Clock, so engine.RealClock and the engine test clocks fit.
type Clock interface {
	Now() time.Time
	// Sleep waits d or until ctx ends; it returns ctx.Err() in the second case.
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

// Class is a quota class of the Lambda API.
type Class int

// The classes. ClassUnlimited is not a bucket: calls of that class pass through.
const (
	// ClassControl is the control plane quota: every call except the ones below
	// (writes and reads alike; GetFunctionConfiguration is here).
	ClassControl Class = iota
	// ClassGetFunction is GetFunction, which has its own, larger quota.
	ClassGetFunction
	// ClassGetPolicy is GetPolicy, which has its own quota.
	ClassGetPolicy
	// ClassUnlimited is the data plane (Invoke): not part of the control plane quota.
	ClassUnlimited

	numBuckets = int(ClassUnlimited)
)

func (c Class) String() string {
	switch c {
	case ClassControl:
		return "control"
	case ClassGetFunction:
		return "get_function"
	case ClassGetPolicy:
		return "get_policy"
	case ClassUnlimited:
		return "unlimited"
	}
	return fmt.Sprintf("class(%d)", int(c))
}

// ClassOf classifies a Lambda API operation by its SDK name (the one the fault
// injector uses too, for example "UpdateFunctionCode").
func ClassOf(op string) Class {
	switch op {
	case "GetFunction":
		return ClassGetFunction
	case "GetPolicy":
		return ClassGetPolicy
	case "Invoke", "InvokeAsync", "InvokeWithResponseStream":
		return ClassUnlimited
	}
	return ClassControl
}

// ClassConfig is the AIMD configuration of one class. Zero fields take the
// default of the class.
type ClassConfig struct {
	// Quota is the account-wide quota of the class, in requests per second.
	Quota float64
	// Floor is the lowest rate a process ever uses, in requests per second.
	Floor float64
	// Cap is the highest rate a process ever uses, in requests per second.
	Cap float64
	// Step is the additive increase per IncreaseEvery, in requests per second.
	Step float64
}

// Config configures New. The zero value is valid: it takes DefaultConfig.
type Config struct {
	// ParallelDeploys is how many deploy processes share the account quota at
	// once (the CI knows its matrix size). Default 1.
	ParallelDeploys int
	// Control, GetFunction and GetPolicy configure the buckets.
	Control, GetFunction, GetPolicy ClassConfig
	// IncreaseEvery is the quiet period that earns one additive increase.
	// Default 5 s.
	IncreaseEvery time.Duration
	// Decrease is the factor applied at a throttle, in (0, 1). Default 0.5.
	Decrease float64
	// Burst is how many calls may go out back to back. Default 1: a process does
	// not bunch its calls, other processes in the account do the same.
	Burst float64
	// MinUtilization is the fraction of the current rate the process must have
	// used during the quiet period for the rate to grow: a process that is not
	// limited (idle, or waiting in a stage hold) does not prove anything about
	// the quota. Default 0.5; negative disables the check.
	MinUtilization float64
	// MaxHold caps a Retry-After pause. Default 30 s.
	MaxHold time.Duration
	// Clock is the time source. Default RealClock.
	Clock Clock
}

// Defaults of Config. See docs/recovery/RATE-LIMIT.md for the reasoning.
const (
	DefaultAccountQuota     = 15.0
	DefaultControlFloor     = 0.5
	DefaultControlCap       = 10.0
	DefaultControlStep      = 0.25
	DefaultGetFunctionQuota = 100.0
	DefaultGetFunctionFloor = 3.0
	DefaultGetFunctionCap   = 50.0
	DefaultGetFunctionStep  = 1.0
	DefaultGetPolicyQuota   = 15.0
	DefaultGetPolicyFloor   = 0.5
	DefaultGetPolicyCap     = 5.0
	DefaultGetPolicyStep    = 0.25
	DefaultIncreaseEvery    = 5 * time.Second
	DefaultDecrease         = 0.5
	DefaultBurst            = 1.0
	DefaultMinUtilization   = 0.5
	DefaultMaxHold          = 30 * time.Second
)

// DefaultConfig returns the proposed configuration.
func DefaultConfig() Config {
	return Config{
		ParallelDeploys: 1,
		Control:         ClassConfig{Quota: DefaultAccountQuota, Floor: DefaultControlFloor, Cap: DefaultControlCap, Step: DefaultControlStep},
		GetFunction:     ClassConfig{Quota: DefaultGetFunctionQuota, Floor: DefaultGetFunctionFloor, Cap: DefaultGetFunctionCap, Step: DefaultGetFunctionStep},
		GetPolicy:       ClassConfig{Quota: DefaultGetPolicyQuota, Floor: DefaultGetPolicyFloor, Cap: DefaultGetPolicyCap, Step: DefaultGetPolicyStep},
		IncreaseEvery:   DefaultIncreaseEvery,
		Decrease:        DefaultDecrease,
		Burst:           DefaultBurst,
		MinUtilization:  DefaultMinUtilization,
		MaxHold:         DefaultMaxHold,
		Clock:           RealClock{},
	}
}

// ErrInvalidConfig is wrapped by the error of New.
var ErrInvalidConfig = errors.New("ratelimit: invalid configuration")

func (c ClassConfig) withDefaults(d ClassConfig) ClassConfig {
	if c.Quota == 0 {
		c.Quota = d.Quota
	}
	if c.Floor == 0 {
		c.Floor = d.Floor
	}
	if c.Cap == 0 {
		c.Cap = d.Cap
	}
	if c.Step == 0 {
		c.Step = d.Step
	}
	return c
}

func (c Config) normalized() (Config, error) {
	d := DefaultConfig()
	if c.ParallelDeploys == 0 {
		c.ParallelDeploys = d.ParallelDeploys
	}
	c.Control = c.Control.withDefaults(d.Control)
	c.GetFunction = c.GetFunction.withDefaults(d.GetFunction)
	c.GetPolicy = c.GetPolicy.withDefaults(d.GetPolicy)
	if c.IncreaseEvery == 0 {
		c.IncreaseEvery = d.IncreaseEvery
	}
	if c.Decrease == 0 {
		c.Decrease = d.Decrease
	}
	if c.Burst == 0 {
		c.Burst = d.Burst
	}
	switch {
	case c.MinUtilization == 0:
		c.MinUtilization = d.MinUtilization
	case c.MinUtilization < 0:
		c.MinUtilization = 0
	}
	if c.MaxHold == 0 {
		c.MaxHold = d.MaxHold
	}
	if c.Clock == nil {
		c.Clock = d.Clock
	}
	if c.ParallelDeploys < 1 {
		return c, fmt.Errorf("%w: ParallelDeploys %d is below 1", ErrInvalidConfig, c.ParallelDeploys)
	}
	if c.Decrease <= 0 || c.Decrease >= 1 {
		return c, fmt.Errorf("%w: Decrease %v is not in (0, 1)", ErrInvalidConfig, c.Decrease)
	}
	if c.IncreaseEvery < 0 || c.MaxHold < 0 || c.Burst < 1 {
		return c, fmt.Errorf("%w: IncreaseEvery, MaxHold or Burst out of range", ErrInvalidConfig)
	}
	for name, cc := range map[string]ClassConfig{"Control": c.Control, "GetFunction": c.GetFunction, "GetPolicy": c.GetPolicy} {
		if cc.Quota < 0 || cc.Floor < 0 || cc.Cap < 0 || cc.Step < 0 || cc.Floor > cc.Cap {
			return c, fmt.Errorf("%w: %s %+v", ErrInvalidConfig, name, cc)
		}
	}
	return c, nil
}

// InitialRate is R0 = clamp(quota / parallelDeploys, floor, cap): the fair share
// of one process.
func InitialRate(cc ClassConfig, parallelDeploys int) float64 {
	if parallelDeploys < 1 {
		parallelDeploys = 1
	}
	return min(max(cc.Quota/float64(parallelDeploys), cc.Floor), cc.Cap)
}

type bucket struct {
	cfg          ClassConfig
	rate         float64
	tokens       float64
	last         time.Time // last refill
	holdUntil    time.Time // Retry-After pause
	lastEvent    time.Time // start of the current quiet period (last decrease or increase)
	lastDecrease time.Time
	calls        float64 // acquires in the current quiet period

	st ClassStats
}

// ClassStats are the counters of one class.
type ClassStats struct {
	// Rate is the current rate, in requests per second.
	Rate float64
	// MinRate and MaxRate are the lowest and highest rate the class has had.
	MinRate, MaxRate float64
	// Calls is how many calls went through; Waited how many of them had to wait
	// and Wait the total time they waited.
	Calls, Waited int64
	Wait          time.Duration
	// Throttles is how many throttled answers were reported; Decreases how many
	// of them halved the rate; Increases how many additive steps happened;
	// Holds how many Retry-After pauses were set.
	Throttles, Decreases, Increases, Holds int64
}

// Stats is a snapshot of the limiter.
type Stats struct {
	Control, GetFunction, GetPolicy ClassStats
}

// Limiter is the adaptive limiter of one process. All workers share it. It is
// safe for concurrent use.
type Limiter struct {
	cfg Config
	clk Clock

	mu sync.Mutex
	b  [numBuckets]bucket

	shared Shared // optional: the control plane bucket shared by the release

	ops opCounters // per operation, for the summary at close
}

// SetShared makes the control plane class also wait for the shared bucket. It is
// set once, before the first call. Nil keeps the local limiter only.
func (l *Limiter) SetShared(s Shared) { l.shared = s }

// New builds a limiter.
func New(cfg Config) (*Limiter, error) {
	cfg, err := cfg.normalized()
	if err != nil {
		return nil, err
	}
	l := &Limiter{cfg: cfg, clk: cfg.Clock}
	now := l.clk.Now()
	for i, cc := range []ClassConfig{cfg.Control, cfg.GetFunction, cfg.GetPolicy} {
		r := InitialRate(cc, cfg.ParallelDeploys)
		l.b[i] = bucket{cfg: cc, rate: r, tokens: cfg.Burst, last: now, lastEvent: now,
			st: ClassStats{Rate: r, MinRate: r, MaxRate: r}}
	}
	return l, nil
}

// Rate is the current rate of a class, in requests per second (0 for ClassUnlimited).
func (l *Limiter) Rate(c Class) float64 {
	if int(c) >= numBuckets || c < 0 {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := &l.b[c]
	b.grow(l.clk.Now(), l.cfg)
	return b.rate
}

// Stats returns a snapshot of the counters.
func (l *Limiter) Stats() Stats {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	snap := func(b *bucket) ClassStats {
		b.grow(now, l.cfg)
		s := b.st
		s.Rate = b.rate
		return s
	}
	return Stats{Control: snap(&l.b[ClassControl]), GetFunction: snap(&l.b[ClassGetFunction]), GetPolicy: snap(&l.b[ClassGetPolicy])}
}

// grow applies the additive increase earned by the quiet time that has passed.
// It is lazy (called with the lock held by every operation) so no goroutine or
// timer is needed.
func (b *bucket) grow(now time.Time, cfg Config) {
	elapsed := now.Sub(b.lastEvent)
	if elapsed < cfg.IncreaseEvery {
		return
	}
	n := int64(elapsed / cfg.IncreaseEvery)
	if b.calls >= cfg.MinUtilization*b.rate*elapsed.Seconds() && b.calls > 0 {
		if r := min(b.cfg.Cap, b.rate+float64(n)*b.cfg.Step); r > b.rate {
			b.rate = r
			b.st.Increases++
			b.st.MaxRate = max(b.st.MaxRate, r)
		}
	}
	b.lastEvent = b.lastEvent.Add(time.Duration(n) * cfg.IncreaseEvery)
	b.calls = 0
}

func (b *bucket) refill(now time.Time, burst float64) {
	if dt := now.Sub(b.last); dt > 0 {
		b.tokens = min(burst, b.tokens+dt.Seconds()*b.rate)
		b.last = now
	}
}

// Acquire blocks until a call of op may be sent. It returns the time the call
// was released, which the caller hands to Report with the answer. A canceled
// context ends the wait with its error and gives the slot back. Calls of
// ClassUnlimited return at once.
func (l *Limiter) Acquire(ctx context.Context, op string) (time.Time, error) {
	c := ClassOf(op)
	if c == ClassUnlimited {
		return l.clk.Now(), ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	if l.shared != nil && c == ClassControl {
		// A failing shared bucket must not stop the deploy: the local bucket decides.
		if w, err := l.shared.Take(ctx, c); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return time.Time{}, ctxErr
			}
		} else if w > 0 {
			if err := l.clk.Sleep(ctx, w); err != nil {
				return time.Time{}, err
			}
			l.ops.of(op).waitedNs.Add(int64(w))
		}
	}
	l.mu.Lock()
	b := &l.b[c]
	now := l.clk.Now()
	b.grow(now, l.cfg)
	b.refill(now, l.cfg.Burst)
	b.calls++
	b.st.Calls++
	var wait time.Duration
	if b.holdUntil.After(now) {
		wait = b.holdUntil.Sub(now)
	}
	b.tokens--
	if b.tokens < 0 && b.rate > 0 {
		wait = max(wait, time.Duration(math.Ceil(-b.tokens/b.rate*float64(time.Second))))
	}
	if wait > 0 {
		b.st.Waited++
		b.st.Wait += wait
	}
	l.mu.Unlock()

	if wait > 0 {
		if err := l.clk.Sleep(ctx, wait); err != nil {
			l.mu.Lock()
			b.tokens = min(l.cfg.Burst, b.tokens+1)
			l.mu.Unlock()
			return time.Time{}, err
		}
		l.ops.of(op).waitedNs.Add(int64(wait))
	}
	return l.clk.Now(), nil
}

// Report tells the limiter how a call that Acquire released at sent ended. A
// throttle (IsThrottle) pauses the class if AWS said Retry-After and, the first
// time per congestion event, multiplies the rate by Decrease. Anything else,
// including a conflict (ResourceConflictException), is not a throttle and changes
// nothing: the additive increase is earned by quiet time, not by successes.
func (l *Limiter) Report(op string, sent time.Time, err error) {
	c := ClassOf(op)
	if c == ClassUnlimited || err == nil || !IsThrottle(err) {
		return
	}
	if ra, ok := RetryAfter(err); ok && l.shared != nil && c == ClassControl {
		// Outside the lock: the shared store may be slow. Its failure changes nothing here.
		_ = l.shared.Pause(context.Background(), c, l.clk.Now().Add(min(ra, l.cfg.MaxHold)))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := &l.b[c]
	now := l.clk.Now()
	b.grow(now, l.cfg)
	b.st.Throttles++
	if ra, ok := RetryAfter(err); ok {
		ra = min(ra, l.cfg.MaxHold)
		if until := now.Add(ra); until.After(b.holdUntil) {
			b.holdUntil = until
			b.st.Holds++
		}
	}
	if !b.lastDecrease.IsZero() && !sent.After(b.lastDecrease) {
		return // same congestion event: a call sent before the last decrease
	}
	b.rate = max(b.cfg.Floor, b.rate*l.cfg.Decrease)
	b.st.MinRate = min(b.st.MinRate, b.rate)
	b.st.Decreases++
	b.tokens = min(b.tokens, 0)
	b.lastDecrease = now
	b.lastEvent = now
	b.calls = 0
}
