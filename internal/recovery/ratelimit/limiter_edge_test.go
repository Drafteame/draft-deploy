package ratelimit

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// Two calls released at the same instant are answered by the same congestion: the second throttle,
// whose call was sent no later than the decrease, does not halve the rate again.
func TestThrottlesOfCallsSentAtTheInstantOfTheDecreaseAreOneEvent(t *testing.T) {
	l, _ := newLimiter(t, func(c *Config) { c.Burst = 2 }) // R0 = 10
	s1 := acquire(t, l, "UpdateAlias")
	s2 := acquire(t, l, "PublishVersion")
	if !s1.Equal(s2) {
		t.Fatalf("the two calls were not released together: %v %v", s1, s2)
	}
	l.Report("UpdateAlias", s1, throttle())
	l.Report("PublishVersion", s2, throttle())
	if r := l.Rate(ClassControl); r != 5 {
		t.Fatalf("rate = %v, want 5 (one decrease for the event)", r)
	}
	if s := l.Stats().Control; s.Decreases != 1 || s.Throttles != 2 {
		t.Fatalf("stats = %+v", s)
	}
}

// A Retry-After that ends before the pause already set does not shorten it, and is not a new hold.
func TestAShorterRetryAfterDoesNotShortenAnExistingHold(t *testing.T) {
	l, clk := newLimiter(t, nil)
	s1 := acquire(t, l, "UpdateAlias")
	s2 := acquire(t, l, "PublishVersion")
	l.Report("UpdateAlias", s1, throttleAfter("20"))
	l.Report("PublishVersion", s2, throttleAfter("5"))
	before := clk.Now()
	acquire(t, l, "UpdateAlias")
	if got := clk.Now().Sub(before); got < 20*time.Second {
		t.Fatalf("waited %v, want the 20 s hold to stand", got)
	}
	if s := l.Stats().Control; s.Holds != 1 {
		t.Fatalf("holds = %d, want 1", s.Holds)
	}
}

// A decrease takes back the burst credit the bucket still holds: the next call waits at the new rate.
func TestDecreaseDiscardsTheBurstCredit(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 3; c.Burst = 2 }) // R0 = 5
	s := acquire(t, l, "UpdateAlias")                                               // one token of the burst is left
	l.Report("UpdateAlias", s, throttle())
	before := clk.Now()
	acquire(t, l, "UpdateAlias")
	if got, want := clk.Now().Sub(before), 400*time.Millisecond; got != want { // 1 token at 2.5/s
		t.Fatalf("waited %v after the decrease, want %v", got, want)
	}
}

// A decrease starts a new quiet period: the increase is earned by IncreaseEvery of quiet AFTER it, not by
// the time that went by before.
func TestDecreaseRestartsTheQuietPeriod(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 3; c.MinUtilization = -1 }) // R0 = 5
	clk.Advance(500 * time.Millisecond)
	s := acquire(t, l, "UpdateAlias")
	l.Report("UpdateAlias", s, throttle()) // 2.5
	clk.Advance(4 * time.Second)
	acquire(t, l, "UpdateAlias") // use inside the new quiet period
	clk.Advance(700 * time.Millisecond)
	if r := l.Rate(ClassControl); r != 2.5 {
		t.Fatalf("rate = %v 4.7 s after the decrease, want 2.5 (a quiet period is IncreaseEvery after it)", r)
	}
	clk.Advance(time.Second)
	if r := l.Rate(ClassControl); r <= 2.5 {
		t.Fatalf("rate = %v after a full quiet period of use, want an increase", r)
	}
}

// The quiet periods are aligned: 7 s of use earn one increase and keep the 2 s past the boundary, so the
// next one is due at 10 s, not at 12 s.
func TestIncreasesFollowTheQuietPeriodBoundaries(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 30; c.MinUtilization = -1 }) // R0 = 0.5, +0.25
	acquire(t, l, "UpdateAlias")
	clk.Advance(7 * time.Second)
	acquire(t, l, "UpdateAlias") // use: 1 increase for the boundary at 5 s
	if r := l.Rate(ClassControl); r != 0.75 {
		t.Fatalf("rate = %v at 7 s, want 0.75", r)
	}
	clk.Advance(3100 * time.Millisecond)
	acquire(t, l, "UpdateAlias")
	if r := l.Rate(ClassControl); r != 1.0 {
		t.Fatalf("rate = %v at 10.1 s, want 1.0 (the boundary at 10 s)", r)
	}
}

// A call whose context ends while it waits for its slot gives the slot back.
func TestAWaitCutShortByTheContextGivesTheSlotBack(t *testing.T) {
	clk := newClock()
	ctx, cancel := context.WithCancel(t.Context())
	cut := &cancelOnSleep{fakeClock: clk, cancel: cancel}
	cfg := DefaultConfig()
	cfg.Clock = cut
	l, err := New(cfg) // 10 req/s, burst 1
	if err != nil {
		t.Fatal(err)
	}
	acquire(t, l, "UpdateAlias") // takes the burst
	if _, err := l.Acquire(ctx, "UpdateAlias"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the canceled wait", err)
	}
	if clk.slept != 0 {
		t.Fatalf("the cut wait advanced the clock by %v", clk.slept)
	}
	before := clk.Now()
	acquire(t, l, "UpdateAlias")
	if got := clk.Now().Sub(before); got != 100*time.Millisecond {
		t.Fatalf("the canceled call kept its slot: the next one waited %v, want 100ms", got)
	}
}

func TestStatsCountWaitsAndTheirDuration(t *testing.T) {
	l, clk := newLimiter(t, nil) // 10 req/s, burst 1
	acquire(t, l, "UpdateAlias")
	acquire(t, l, "UpdateAlias")
	acquire(t, l, "UpdateAlias")
	s := l.Stats().Control
	if s.Calls != 3 || s.Waited != 2 || s.Wait != 200*time.Millisecond || clk.slept != s.Wait {
		t.Fatalf("stats = %+v, slept %v: want 3 calls, 2 waited, 200ms", s, clk.slept)
	}
}

// Invoke is not paced, but a call with an ended context is still not sent.
func TestUnlimitedClassHonoursACanceledContext(t *testing.T) {
	l, _ := newLimiter(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Acquire(ctx, "Invoke"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestRetryAfterZeroIsAnAnswer(t *testing.T) {
	if d, ok := parseRetryAfter("0", time.Now()); !ok || d != 0 {
		t.Fatalf("Retry-After 0 parsed as %v %v", d, ok)
	}
	if d, ok := RetryAfter(throttleAfter("0")); !ok || d != 0 {
		t.Fatalf("RetryAfter(0) = %v %v", d, ok)
	}
}

// The numbers of the table of docs/recovery/RATE-LIMIT.md section 3.
func TestDefaultConfigIsTheDocumentedOne(t *testing.T) {
	c := DefaultConfig()
	want := map[string]ClassConfig{
		"control":      {Quota: 15, Floor: 0.5, Cap: 10, Step: 0.25},
		"get_function": {Quota: 100, Floor: 3, Cap: 50, Step: 1},
		"get_policy":   {Quota: 15, Floor: 0.5, Cap: 5, Step: 0.25},
	}
	got := map[string]ClassConfig{"control": c.Control, "get_function": c.GetFunction, "get_policy": c.GetPolicy}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %+v, want %+v", name, got[name], w)
		}
	}
	if c.IncreaseEvery != 5*time.Second || c.Decrease != 0.5 || c.Burst != 1 || c.MaxHold != 30*time.Second || c.MinUtilization != 0.5 {
		t.Errorf("config = %+v", c)
	}
	for class, name := range map[Class]string{ClassControl: "control", ClassGetFunction: "get_function", ClassGetPolicy: "get_policy", ClassUnlimited: "unlimited"} {
		if class.String() != name {
			t.Errorf("Class(%d).String() = %q, want %q", int(class), class.String(), name)
		}
	}
	// R0 = clamp(quota / parallelDeploys, floor, cap) for the three classes.
	for _, tc := range []struct {
		n                    int
		control, get, policy float64
	}{{1, 10, 50, 5}, {2, 7.5, 50, 5}, {3, 5, 33.333333333333336, 5}, {30, 0.5, 3.3333333333333335, 0.5}, {100, 0.5, 3, 0.5}} {
		l, _ := newLimiter(t, func(c *Config) { c.ParallelDeploys = tc.n })
		if l.Rate(ClassControl) != tc.control || l.Rate(ClassGetFunction) != tc.get || l.Rate(ClassGetPolicy) != tc.policy {
			t.Errorf("parallel %d: rates %v %v %v, want %v %v %v", tc.n, l.Rate(ClassControl), l.Rate(ClassGetFunction), l.Rate(ClassGetPolicy), tc.control, tc.get, tc.policy)
		}
	}
}

func httpStatusErr(code int) error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code, Header: http.Header{}}},
		Err:      errors.New("status"),
	}}
}

// Every throttle code AWS uses across the services of the deploy, and a bare HTTP 429, is a throttle; a 5xx, a
// timeout or a busy function (409) never is, so they neither slow the process nor are sent again as one.
func TestEveryThrottleCodeIsAThrottleAndNothingElseIs(t *testing.T) {
	for _, code := range []string{"ThrottlingException", "Throttling", "ThrottledException", "TooManyRequestsException",
		"ProvisionedThroughputExceededException", "RequestLimitExceeded", "SlowDown", "RequestThrottled", "RequestThrottledException"} {
		if !IsThrottle(&stubAPIError{code: code}) {
			t.Errorf("%s is not classified as a throttle", code)
		}
	}
	if !IsThrottle(httpStatusErr(429)) {
		t.Error("a bare HTTP 429 is a throttle")
	}
	for name, err := range map[string]error{
		"HTTP 500": httpStatusErr(500), "HTTP 503": httpStatusErr(503), "HTTP 409": httpStatusErr(409), "HTTP 408": httpStatusErr(408),
		"ServiceException":  &stubAPIError{code: "ServiceException"},
		"InternalFailure":   &stubAPIError{code: "InternalFailure"},
		"RequestTimeout":    &stubAPIError{code: "RequestTimeout"},
		"ValidationError":   &stubAPIError{code: "ValidationException"},
		"AccessDenied":      &stubAPIError{code: "AccessDeniedException"},
		"deadline exceeded": context.DeadlineExceeded,
	} {
		if IsThrottle(err) {
			t.Errorf("%s must not be a throttle", name)
		}
	}
}
