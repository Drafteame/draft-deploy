package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

func TestPolicyDelayGrowsExponentiallyWithJitterAndACap(t *testing.T) {
	t.Parallel()
	low := engine.Policy{Base: 100 * time.Millisecond, Max: time.Second, Rand: func() float64 { return 0 }}
	high := engine.Policy{Base: 100 * time.Millisecond, Max: time.Second, Rand: func() float64 { return 0.999999 }}
	// ceiling: 100, 200, 400, 800, 1000 (cap), 1000...; the delay is in [ceiling/2, ceiling].
	for i, ceil := range []time.Duration{100, 200, 400, 800, 1000, 1000, 1000} {
		ceil *= time.Millisecond
		lo, hi := low.Delay(i+1), high.Delay(i+1)
		if lo != ceil/2 {
			t.Errorf("retry %d: lowest delay %v, want %v", i+1, lo, ceil/2)
		}
		if hi < ceil-time.Millisecond || hi > ceil {
			t.Errorf("retry %d: highest delay %v, want about %v", i+1, hi, ceil)
		}
	}
	if d := low.Delay(1 << 20); d != 500*time.Millisecond { // no overflow far past the cap
		t.Errorf("huge attempt number: %v", d)
	}
	// Real jitter: not constant.
	jittery := engine.Policy{Base: time.Second, Max: time.Minute}
	seen := map[time.Duration]bool{}
	for range 20 {
		d := jittery.Delay(3)
		if d < 2*time.Second || d > 4*time.Second {
			t.Fatalf("delay %v out of [2s, 4s]", d)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatal("no jitter")
	}
}

func TestRetriesWithExponentialBackoffAndJitterOnAnInjectedClock(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for range 3 {
		e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded")})
	}
	jitter := []float64{0, 0.5, 0.999999}
	i := 0
	en := e.engineWith(engine.Policy{Base: 100 * time.Millisecond, Max: 10 * time.Second, MaxAttempts: 5,
		Rand: func() float64 { v := jitter[i%len(jitter)]; i++; return v }})
	start := e.clock.Now()
	res, err := en.Run(t.Context(), e.spec(256))
	if err != nil {
		t.Fatal(err)
	}
	// Three throttles then success: waits of ceiling 100, 200, 400 ms with jitter 0, 0.5, ~1.
	// (The DynamoDB writes do not retry here, so jitter is consumed only by these three waits.)
	want := []time.Duration{50 * time.Millisecond, 150 * time.Millisecond, 400 * time.Millisecond} // the last one is just under 400 ms
	if len(e.clock.Sleeps) != 3 || e.clock.Sleeps[0] != want[0] || e.clock.Sleeps[1] != want[1] ||
		e.clock.Sleeps[2] < 399*time.Millisecond || e.clock.Sleeps[2] > 400*time.Millisecond {
		t.Fatalf("sleeps = %v, want %v", e.clock.Sleeps, want)
	}
	if got := e.clock.Now().Sub(start); got < 590*time.Millisecond {
		t.Fatalf("the injected clock only advanced %v", got)
	}
	if res.Attempts != 4 || res.RetryCount != 3 || res.ThrottledCount != 3 || res.Status != model.StepConfirmed ||
		res.Backoff != (e.clock.Sleeps[0]+e.clock.Sleeps[1]+e.clock.Sleeps[2]).Milliseconds() {
		t.Fatalf("result = %+v", res)
	}
	if e.lam.CallCount("UpdateFunctionConfiguration") != 4 {
		t.Fatalf("calls = %d", e.lam.CallCount("UpdateFunctionConfiguration"))
	}
	if st := e.steps(); len(st) != 1 {
		t.Fatalf("a throttled call must not create steps: %d", len(st))
	}
}

func TestBusyFunctionIsRetriedAndExhaustionFailsTheStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for range 3 {
		e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.ResourceConflictException{Message: aws.String("An update is in progress")})
	}
	res, err := e.engineWith(engine.Policy{MaxAttempts: 3, Rand: func() float64 { return 0 }}).Run(t.Context(), e.spec(256))
	var sf *engine.StepFailedError
	if !errors.Is(err, engine.ErrRetriesExhausted) || !errors.As(err, &sf) {
		t.Fatalf("err = %v", err)
	}
	if res.Status != model.StepFailed || res.Attempts != 3 || res.RetryCount != 2 || len(e.clock.Sleeps) != 2 {
		t.Fatalf("res = %+v sleeps = %v", res, e.clock.Sleeps)
	}
	if telemetry.ClassifyError(err) != telemetry.ClassConflict {
		t.Fatalf("class = %s, want the class of the last error", telemetry.ClassifyError(err))
	}
	if e.step(1).Status != model.StepFailed || e.memory() != 128 {
		t.Fatal("exhausted retries must leave a FAILED step and AWS untouched")
	}
}

func TestACanceledContextEndsTheBackoffAndLeavesTheIntent(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{})
	ctx, cancel := context.WithCancel(t.Context())
	spec := e.spec(256)
	inner := spec.Call
	spec.Call = func(c context.Context) (string, error) { cancel(); return inner(c) }
	_, err := e.engine().Run(ctx, spec)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got := e.step(1); got.Status != model.StepIntent {
		t.Fatalf("step = %+v, want INTENT (nothing more can be written safely)", got)
	}
}

// An AWS call that keeps being throttled gets 12 attempts by default (the Lambda quota is shared by every deploy of the
// account); one that keeps meeting a busy function still gets 6; MaxAttempts, when set, applies to both.
func TestThrottledCallsGetTwelveAttemptsByDefault(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err      error
		policy   engine.Policy
		attempts int
	}{
		"throttle, default":  {&lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded")}, engine.Policy{}, 12},
		"conflict, default":  {&lambdatypes.ResourceConflictException{Message: aws.String("busy")}, engine.Policy{}, 6},
		"throttle, explicit": {&lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded")}, engine.Policy{MaxAttempts: 3}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			for range 20 {
				e.lam.RejectNext("UpdateFunctionConfiguration", tc.err)
			}
			tc.policy.Rand = func() float64 { return 0 }
			res, err := e.engineWith(tc.policy).Run(t.Context(), e.spec(256))
			if !errors.Is(err, engine.ErrRetriesExhausted) || res.Attempts != tc.attempts {
				t.Fatalf("err = %v attempts = %d, want %d", err, res.Attempts, tc.attempts)
			}
		})
	}
}

// The wait after a throttle is at least the Retry-After AWS gave.
func TestTheWaitAfterAThrottleIsAtLeastRetryAfter(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String("7")})
	res, err := e.engineWith(engine.Policy{Rand: func() float64 { return 0 }}).Run(t.Context(), e.spec(256))
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("err = %v res = %+v", err, res)
	}
	if len(e.clock.Sleeps) != 1 || e.clock.Sleeps[0] != 7*time.Second {
		t.Fatalf("sleeps = %v, want the 7 s of Retry-After (the policy alone waits 100 ms)", e.clock.Sleeps)
	}
}

func sumOf(ds []time.Duration) (t time.Duration) {
	for _, d := range ds {
		t += d
	}
	return t
}

// A throttle that lasts ends within the waiting cap, however long AWS asks to wait: the step fails
// exhausted (a throttle: nothing was applied) after a few attempts, not after 12 waits of a minute.
func TestAPersistentThrottleEndsWithinTheWaitCap(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for range 30 {
		e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String("60")})
	}
	res, err := e.engineWith(engine.Policy{Rand: func() float64 { return 0 }}).Run(t.Context(), e.spec(256))
	if !errors.Is(err, engine.ErrRetriesExhausted) || telemetry.ClassifyError(err) != telemetry.ClassThrottle {
		t.Fatalf("err = %v", err)
	}
	if got := sumOf(e.clock.Sleeps); got > ratelimit.DefaultWaitCap || res.Attempts >= 12 {
		t.Fatalf("waited %s over %d attempts: the cap is %s", got, res.Attempts, ratelimit.DefaultWaitCap)
	}
}

type alwaysThrottled struct{ ratelimit.ReadAPI }

func (alwaysThrottled) GetAlias(context.Context, *lambda.GetAliasInput, ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return nil, &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String("20")}
}

// The reads inside the Call and the engine retries around them draw from ONE budget: a persistent throttle
// costs about the cap in all, not 12 attempts of the engine times 12 of each read.
func TestNestedRetriesShareTheWaitCap(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	lim, err := ratelimit.New(ratelimit.Config{Clock: e.clock})
	if err != nil {
		t.Fatal(err)
	}
	rd := ratelimit.WrapReads(lim, alwaysThrottled{}, ratelimit.ReadPolicy{Clock: e.clock, Rand: func() float64 { return 0 }})
	spec := e.spec(256)
	spec.Call = func(ctx context.Context) (string, error) {
		_, err := rd.GetAlias(ctx, &lambda.GetAliasInput{})
		return "", err
	}
	_, err = e.engineWith(engine.Policy{Rand: func() float64 { return 0 }}).Run(t.Context(), spec)
	if !errors.Is(err, engine.ErrRetriesExhausted) || telemetry.ClassifyError(err) != telemetry.ClassThrottle {
		t.Fatalf("err = %v", err)
	}
	if got := sumOf(e.clock.Sleeps); got > ratelimit.DefaultWaitCap {
		t.Fatalf("waited %s in all (nested read retries and engine retries), the cap is %s", got, ratelimit.DefaultWaitCap)
	}
}
