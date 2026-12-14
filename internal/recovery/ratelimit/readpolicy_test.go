package ratelimit

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
)

// sleepLog is a Clock that records the sleeps and moves no time.
type sleepLog struct {
	*fakeClock
	sleeps []time.Duration
}

func (s *sleepLog) Sleep(ctx context.Context, d time.Duration) error {
	s.sleeps = append(s.sleeps, d)
	return s.fakeClock.Sleep(ctx, d)
}

func persistentThrottle(n int) *scripted {
	in := newScripted()
	for range n {
		in.errs["GetAlias"] = append(in.errs["GetAlias"], throttle())
	}
	return in
}

// The default policy: 12 attempts, equal jitter in [c/2, c] with c = min(20 s, 200 ms * 2^(n-1)).
func TestDefaultReadPolicyBackoff(t *testing.T) {
	for _, tc := range []struct {
		name string
		rand float64
		want []time.Duration
	}{
		{"lowest jitter", 0, ms(100, 200, 400, 800, 1600, 3200, 6400, 10000, 10000, 10000, 10000)},
		{"highest jitter", 1, ms(200, 400, 800, 1600, 3200, 6400, 12800, 20000, 20000, 20000, 20000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := newLimiter(t, nil)
			in := persistentThrottle(50)
			pc := &sleepLog{fakeClock: newClock()}
			c := Wrap(l, in, WithReadPolicy(ReadPolicy{Clock: pc, Rand: func() float64 { return tc.rand }}))
			if _, err := c.GetAlias(t.Context(), &lambda.GetAliasInput{}); !IsThrottle(err) {
				t.Fatalf("err = %v", err)
			}
			if in.calls["GetAlias"] != 12 {
				t.Fatalf("%d attempts, want 12", in.calls["GetAlias"])
			}
			if len(pc.sleeps) != len(tc.want) {
				t.Fatalf("sleeps %v, want %v", pc.sleeps, tc.want)
			}
			for i, d := range pc.sleeps {
				// the top of the jitter range is open: allow a nanosecond-scale rounding
				if diff := d - tc.want[i]; diff < -time.Millisecond || diff > time.Millisecond {
					t.Fatalf("sleeps %v, want %v", pc.sleeps, tc.want)
				}
			}
		})
	}
}

// The wait is never less than the Retry-After AWS gave, and never more than it plus nothing: a Retry-After
// above the backoff replaces it.
func TestReadPolicyHonoursRetryAfterOverBackoff(t *testing.T) {
	p := ReadPolicy{Rand: func() float64 { return 0 }}
	if d := p.delay(1, throttleAfter("7")); d != 7*time.Second {
		t.Fatalf("delay with Retry-After 7 s = %s", d)
	}
	if d := p.delay(1, throttleAfter("0")); d != 100*time.Millisecond {
		t.Fatalf("delay with Retry-After 0 = %s, want the backoff", d)
	}
	if d := p.delay(1, throttle()); d != 100*time.Millisecond {
		t.Fatalf("delay without Retry-After = %s, want the backoff", d)
	}
}

func ms(v ...int) []time.Duration {
	out := make([]time.Duration, len(v))
	for i, x := range v {
		out[i] = time.Duration(x) * time.Millisecond
	}
	return out
}

// Which operations are retried: every Get*/List* of the control plane and GetFunction and GetPolicy are
// reads (the throttled ones are sent again); every other control plane call is a write (one attempt unless
// WithWriteRetry); Invoke is never retried.
func TestRetryPolicyOfEveryOperationOfFull(t *testing.T) {
	l, clk := newLimiter(t, nil)
	reads := newWrapper(l, []Option{WithReadPolicy(ReadPolicy{Clock: clk})})
	withWrites := newWrapper(l, []Option{WithWriteRetry(ReadPolicy{Clock: clk})})
	typ := reflect.TypeOf((*Full)(nil)).Elem()
	for i := range typ.NumMethod() {
		op := typ.Method(i).Name
		isRead := strings.HasPrefix(op, "Get") || strings.HasPrefix(op, "List")
		switch {
		case op == "Invoke":
			if reads.policy(op) != nil || withWrites.policy(op) != nil {
				t.Errorf("%s (data plane) must never be retried", op)
			}
		case isRead:
			if reads.policy(op) == nil || withWrites.policy(op) == nil || reads.policy(op) != reads.read {
				t.Errorf("%s is a read: a throttle must be retried by default", op)
			}
		default:
			if reads.policy(op) != nil {
				t.Errorf("%s is a write: it must not be retried unless WithWriteRetry", op)
			}
			if withWrites.policy(op) != withWrites.write || withWrites.write == nil {
				t.Errorf("%s is a write: WithWriteRetry must retry a throttle", op)
			}
		}
	}
	for _, op := range []string{"InvokeAsync", "InvokeWithResponseStream"} {
		if withWrites.policy(op) != nil {
			t.Errorf("%s (data plane) must never be retried", op)
		}
	}
}

// Invoke through a client that retries writes is still a single attempt.
func TestInvokeIsNeverRetried(t *testing.T) {
	l, clk := newLimiter(t, nil)
	n := 0
	w := newWrapper(l, []Option{WithWriteRetry(ReadPolicy{Clock: clk}), WithReadPolicy(ReadPolicy{Clock: clk})})
	_, err := do(t.Context(), w, "Invoke", func() (*lambda.InvokeOutput, error) { n++; return nil, throttle() })
	if !IsThrottle(err) || n != 1 {
		t.Fatalf("err %v after %d calls, want the throttle after 1", err, n)
	}
}

// A context that ends while a read waits to be sent again ends the call with no output and the context error.
func TestACanceledWaitBetweenRetriesReturnsNoOutput(t *testing.T) {
	l, _ := newLimiter(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	clk := &cancelOnSleep{fakeClock: newClock(), cancel: cancel}
	c := Wrap(l, persistentThrottle(5), WithReadPolicy(ReadPolicy{Clock: clk}))
	out, err := c.GetAlias(ctx, &lambda.GetAliasInput{})
	if !errors.Is(err, context.Canceled) || out != nil {
		t.Fatalf("out %v err %v, want nil and context.Canceled", out, err)
	}
}

type cancelOnSleep struct {
	*fakeClock
	cancel func()
}

func (c *cancelOnSleep) Sleep(ctx context.Context, d time.Duration) error {
	c.cancel()
	return c.fakeClock.Sleep(ctx, d)
}
