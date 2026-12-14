// Package sim is the simulation harness behind docs/recovery/RATE-LIMIT.md: a
// fake Lambda control plane with an ACCOUNT-wide token bucket shared by many
// simulated deploy processes, each with its own limiter. It answers "does a
// prod-sized release finish faster than today under the 15 req/s quota".
//
// Nothing here is production code. Every duration is virtual: Run functions must
// be called inside a testing/synctest bubble (see sim_test.go), where time.Now,
// time.Sleep and timers run on a fake clock that advances when every goroutine
// is blocked. That is why the simulated processes use the real time package and
// the real ratelimit.RealClock.
package sim

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// AccountConfig is the quota of the simulated account.
type AccountConfig struct {
	// Control, GetFunction and GetPolicy are the quotas in requests per second
	// (measured in dev: 15, 100, 15).
	Control, GetFunction, GetPolicy float64
	// BurstSeconds is the bucket size in seconds of quota (1 = a full second of burst).
	BurstSeconds float64
	// RetryAfter is what a throttled answer asks for.
	RetryAfter time.Duration
	// Latency of an accepted call (control plane write, control plane read,
	// GetFunction) and of a rejection.
	WriteLatency, ReadLatency, GetFunctionLatency, RejectLatency time.Duration
}

// DefaultAccount is the account measured in dev.
func DefaultAccount() AccountConfig {
	return AccountConfig{
		Control: 15, GetFunction: 100, GetPolicy: 15, BurstSeconds: 1, RetryAfter: time.Second,
		WriteLatency: 300 * time.Millisecond, ReadLatency: 100 * time.Millisecond,
		GetFunctionLatency: 80 * time.Millisecond, RejectLatency: 50 * time.Millisecond,
	}
}

type acctBucket struct {
	rate, burst, tokens float64
	last                time.Time
	accepted, throttled int64
	// win holds the arrival times of the accepted calls of the last second, to
	// measure the peak the account really saw.
	peak int
	win  []time.Time
}

// Account is the fake control plane of one AWS account and region.
type Account struct {
	cfg AccountConfig
	mu  sync.Mutex
	b   [3]acctBucket
	ops map[string]int64 // accepted calls by operation
}

// NewAccount builds the account. Call it inside the bubble.
func NewAccount(cfg AccountConfig) *Account {
	a := &Account{cfg: cfg, ops: map[string]int64{}}
	now := time.Now()
	for i, q := range []float64{cfg.Control, cfg.GetFunction, cfg.GetPolicy} {
		burst := q * cfg.BurstSeconds
		a.b[i] = acctBucket{rate: q, burst: burst, tokens: burst, last: now}
	}
	return a
}

// writes is the set of operations that mutate (they take the write latency; the
// quota counts reads and writes alike).
var writes = map[string]bool{
	"UpdateFunctionCode": true, "UpdateFunctionConfiguration": true, "PublishVersion": true, "UpdateAlias": true,
	"CreateAlias": true, "DeleteFunction": true, "PutFunctionConcurrency": true, "DeleteFunctionConcurrency": true,
	"TagResource": true, "UntagResource": true, "AddPermission": true, "RemovePermission": true,
	"CreateEventSourceMapping": true, "UpdateEventSourceMapping": true, "DeleteEventSourceMapping": true,
}

// Call is one API call: the quota decides at arrival, then the call takes its
// latency. A rejection is a TooManyRequestsException with RetryAfterSeconds and
// does not consume quota. Invoke is data plane and always succeeds.
func (a *Account) Call(ctx context.Context, op string) error {
	c := ratelimit.ClassOf(op)
	if c == ratelimit.ClassUnlimited {
		return nil
	}
	a.mu.Lock()
	b := &a.b[c]
	now := time.Now()
	b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	b.last = now
	ok := b.tokens >= 1
	if ok {
		b.tokens--
		b.accepted++
		a.ops[op]++
		b.win = append(b.win, now)
		i := 0
		for i < len(b.win) && now.Sub(b.win[i]) > time.Second {
			i++
		}
		b.win = b.win[i:]
		b.peak = max(b.peak, len(b.win))
	} else {
		b.throttled++
	}
	a.mu.Unlock()

	lat := a.cfg.ReadLatency
	switch {
	case !ok:
		lat = a.cfg.RejectLatency
	case c == ratelimit.ClassGetFunction:
		lat = a.cfg.GetFunctionLatency
	case writes[op]:
		lat = a.cfg.WriteLatency
	}
	if err := sleep(ctx, lat); err != nil {
		return err
	}
	if !ok {
		return &types.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String(strconv.Itoa(int(a.cfg.RetryAfter / time.Second)))}
	}
	return nil
}

// AccountStats are the totals the account saw.
type AccountStats struct {
	Control, GetFunction, GetPolicy ClassTotals
}

// ClassTotals counts the calls of a class.
type ClassTotals struct {
	Accepted, Throttled int64
	// PeakPerSecond is the most accepted calls in any one second.
	PeakPerSecond int
}

// Stats returns the totals.
func (a *Account) Stats() AccountStats {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := func(b *acctBucket) ClassTotals {
		return ClassTotals{Accepted: b.accepted, Throttled: b.throttled, PeakPerSecond: b.peak}
	}
	return AccountStats{Control: t(&a.b[0]), GetFunction: t(&a.b[1]), GetPolicy: t(&a.b[2])}
}

func sleep(ctx context.Context, d time.Duration) error {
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

// Ops returns how many calls of each operation the account accepted.
func (a *Account) Ops() map[string]int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]int64, len(a.ops))
	for k, v := range a.ops {
		out[k] = v
	}
	return out
}
