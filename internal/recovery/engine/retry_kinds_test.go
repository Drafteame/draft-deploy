package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

type recordingClock struct{ sleeps []time.Duration }

func (c *recordingClock) Now() time.Time { return time.Unix(1_000_000, 0) }
func (c *recordingClock) Sleep(ctx context.Context, d time.Duration) error {
	c.sleeps = append(c.sleeps, d)
	return ctx.Err()
}

// A throttle of a DynamoDB WRITE is not an AWS call being refused: it gets the default 6 attempts (not the 12
// of a throttled Lambda call), ignores any Retry-After and spends nothing of the waiting budget of the call
// chain.
func TestADynamoWriteThrottleIsNotTreatedLikeALambdaThrottle(t *testing.T) {
	t.Parallel()
	throttle := &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String("45")}
	ctx := ratelimit.WithBudget(t.Context(), time.Second) // too small for a single wait of an AWS call
	clk := &recordingClock{}
	calls := 0
	err := engine.Policy{Rand: func() float64 { return 0 }}.RunWrite(ctx, clk, func() error { calls++; return throttle }, nil)
	if !errors.Is(err, engine.ErrWriteRetriesExhausted) || errors.Is(err, engine.ErrRetriesExhausted) {
		t.Fatalf("err = %v, want the write sentinel", err)
	}
	if calls != engine.DefaultMaxAttempts {
		t.Fatalf("%d attempts, want %d", calls, engine.DefaultMaxAttempts)
	}
	for _, d := range clk.sleeps {
		if d > 20*time.Second {
			t.Fatalf("waited %v: a write must not honour a Retry-After", d)
		}
	}
	if got := ratelimit.BudgetFrom(ctx).Left(); got != time.Second {
		t.Fatalf("budget left %v: a DynamoDB write must not draw from the AWS call budget", got)
	}
}

// A Retry-After longer than a minute is bounded: the step does not sleep an hour because AWS asked.
func TestRetryAfterIsBoundedToAMinute(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String("3600")})
	res, err := e.engineWith(engine.Policy{Rand: func() float64 { return 0 }}).Run(t.Context(), e.spec(256))
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("err = %v res = %+v", err, res)
	}
	if len(e.clock.Sleeps) != 1 || e.clock.Sleeps[0] != time.Minute {
		t.Fatalf("sleeps = %v, want 1m", e.clock.Sleeps)
	}
}

// The waiting budget is what bounds an AWS call, nothing else does: a conflict (busy function) draws from it too.
func TestAConflictDrawsFromTheWaitBudgetToo(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for range 20 {
		e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.ResourceConflictException{Message: aws.String("busy")})
	}
	ctx := ratelimit.WithBudget(t.Context(), time.Nanosecond)
	_, err := e.engineWith(engine.Policy{Rand: func() float64 { return 0 }}).Run(ctx, e.spec(256))
	if !errors.Is(err, engine.ErrRetriesExhausted) {
		t.Fatalf("err = %v", err)
	}
	if len(e.clock.Sleeps) != 0 {
		t.Fatalf("slept %v with a spent budget", e.clock.Sleeps)
	}
}
