package alias_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
)

// advClock is a clock whose Sleep moves time, so a busy window of a function can pass while a step waits.
type advClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func (c *advClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *advClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.sleeps = append(c.sleeps, d)
	return nil
}

func (c *advClock) slept() (total time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, d := range c.sleeps {
		total += d
	}
	return total
}

// busyInvoker is a function with reserved concurrency 1: it stays busy for `busy` after each answer (the
// extensions of the runtime still work) and throttles every Invoke that arrives in that window.
type busyInvoker struct {
	inner      awsapi.LambdaInvoker
	clk        *advClock
	busy       time.Duration
	retryAfter string
	mu         sync.Mutex
	busyUntil  time.Time
	ok         int
	throttled  int
}

func (b *busyInvoker) Invoke(ctx context.Context, in *lambda.InvokeInput, o ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clk.Now()
	if now.Before(b.busyUntil) {
		b.throttled++
		return nil, &lambdatypes.TooManyRequestsException{Message: aws.String("Rate Exceeded."), RetryAfterSeconds: aws.String(b.retryAfter)}
	}
	out, err := b.inner.Invoke(ctx, in, o...)
	if err == nil {
		b.ok++
		b.busyUntil = now.Add(b.busy)
	}
	return out, err
}

func (e *env) busyController(t *testing.T, busy time.Duration, retryAfter string) (*alias.Controller, *busyInvoker, *advClock) {
	t.Helper()
	clk := &advClock{now: time.Unix(1_700_000_000, 0)}
	inv := &busyInvoker{inner: e.lam, clk: clk, busy: busy, retryAfter: retryAfter}
	c, err := alias.New(alias.Config{
		Engine: e.eng, Steps: e.store, PK: pk, OpID: opID, Lambda: e.lam, Invoker: inv, Metrics: e.cw, Clock: clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, inv, clk
}

// DEV-1062: a function with reserved concurrency 1 stays busy a few hundred ms after each answer. The three
// pings of ValidateService are spaced, so none is throttled and the step runs once: exactly three answers.
func TestValidateServicePingsAreSpacedOnAConcurrencyOneFunction(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	c, inv, clk := e.busyController(t, 300*time.Millisecond, "")
	if err := c.ValidateService(t.Context(), e.params(true), alias.Baseline{}); err != nil {
		t.Fatal(err)
	}
	if inv.ok != 3 || inv.throttled != 0 {
		t.Fatalf("answers = %d, throttled = %d, want 3 and 0 (the step must not be repeated)", inv.ok, inv.throttled)
	}
	if got := clk.slept(); got != 2*time.Second {
		t.Fatalf("waited %v between the pings, want 2s (two gaps of 1s)", got)
	}
}

// A function busy for longer than the gap throttles the next ping once: it is sent again in place, and the pings
// that passed are not repeated.
func TestValidateServiceThrottledPingIsRetriedInPlace(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	c, inv, _ := e.busyController(t, 1500*time.Millisecond, "")
	if err := c.ValidateService(t.Context(), e.params(true), alias.Baseline{}); err != nil {
		t.Fatal(err)
	}
	if inv.ok != 3 || inv.throttled == 0 {
		t.Fatalf("answers = %d, throttled = %d, want exactly 3 answers and at least one throttle retried in place", inv.ok, inv.throttled)
	}
}

// A function that stays busy fails the healthcheck, as before, after waiting at most about a minute in total
// (a Retry-After of an hour counts for one minute and the budget bounds the sum).
func TestValidateServiceThrottleWaitIsBoundedToAMinute(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	c, inv, clk := e.busyController(t, time.Hour, "3600")
	err := c.ValidateService(t.Context(), e.params(true), alias.Baseline{})
	if !errors.Is(err, alias.ErrHealthcheck) {
		t.Fatalf("err = %v, want the healthcheck failure", err)
	}
	// One gap of 1s between the pings, then the retries of the second ping: at most one minute.
	if got := clk.slept(); got > time.Minute+time.Second {
		t.Fatalf("waited %v in total, want at most 1m of retries plus the 1s gap", got)
	}
	if inv.ok != 1 {
		t.Fatalf("answers = %d, want 1 (the first ping passed and was not repeated)", inv.ok)
	}
}
