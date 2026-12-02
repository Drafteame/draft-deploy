package ratelimit

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// fakeClock never sleeps: Sleep moves its own time forward by d. It is what makes
// the tests instantaneous and deterministic.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
	// slept is the total of the sleeps, to assert how long callers waited.
	slept time.Duration
}

func newClock() *fakeClock { return &fakeClock{now: time.Unix(1_000_000, 0)} }

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.slept += d
	c.mu.Unlock()
	return nil
}

func throttle() error {
	return &types.TooManyRequestsException{Message: aws.String("Rate exceeded"), ErrorCodeOverride: aws.String("TooManyRequestsException")}
}

func throttleAfter(sec string) error {
	return &types.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String(sec)}
}

func newLimiter(t *testing.T, mutate func(*Config)) (*Limiter, *fakeClock) {
	t.Helper()
	clk := newClock()
	cfg := DefaultConfig()
	cfg.Clock = clk
	if mutate != nil {
		mutate(&cfg)
	}
	l, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return l, clk
}

func acquire(t *testing.T, l *Limiter, op string) time.Time {
	t.Helper()
	sent, err := l.Acquire(t.Context(), op)
	if err != nil {
		t.Fatalf("Acquire(%s): %v", op, err)
	}
	return sent
}

func TestInitialRate(t *testing.T) {
	cc := DefaultConfig().Control
	for _, tc := range []struct {
		parallel int
		want     float64
	}{
		{0, 10}, {1, 10}, {2, 7.5}, {3, 5}, {15, 1}, {30, 0.5}, {31, 0.5}, {500, 0.5},
	} {
		if got := InitialRate(cc, tc.parallel); got != tc.want {
			t.Errorf("parallel %d: R0 = %v, want %v", tc.parallel, got, tc.want)
		}
	}
	l, _ := newLimiter(t, func(c *Config) { c.ParallelDeploys = 30 })
	if r := l.Rate(ClassControl); r != 0.5 {
		t.Errorf("control R0 with 30 parallel deploys = %v", r)
	}
	if r := l.Rate(ClassGetFunction); r != 3.3333333333333335 {
		t.Errorf("get_function R0 with 30 parallel deploys = %v", r)
	}
}

func TestPacesCallsAtTheRate(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 15 }) // R0 = 1/s
	start := clk.Now()
	for range 6 {
		acquire(t, l, "UpdateAlias")
	}
	// Burst of 1: the first goes out at once, the other five one second apart.
	if got := clk.Now().Sub(start); got != 5*time.Second {
		t.Fatalf("6 calls took %v, want 5s", got)
	}
	if s := l.Stats().Control; s.Calls != 6 || s.Waited != 5 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestFirstThrottleHalvesAndLaterOnesOfTheSameEventDoNot(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 3 }) // R0 = 5
	s1 := acquire(t, l, "UpdateFunctionCode")
	s2 := acquire(t, l, "PublishVersion")
	clk.Advance(100 * time.Millisecond)
	l.Report("UpdateFunctionCode", s1, throttle())
	if r := l.Rate(ClassControl); r != 2.5 {
		t.Fatalf("after the first throttle rate = %v, want 2.5", r)
	}
	// s2 was sent before the decrease: same congestion event.
	l.Report("PublishVersion", s2, throttle())
	if r := l.Rate(ClassControl); r != 2.5 {
		t.Fatalf("a throttle of the same event halved again: %v", r)
	}
	clk.Advance(time.Second)
	s3 := acquire(t, l, "UpdateAlias")
	l.Report("UpdateAlias", s3, throttle())
	if r := l.Rate(ClassControl); r != 1.25 {
		t.Fatalf("a new event must halve again: %v", r)
	}
	if s := l.Stats().Control; s.Throttles != 3 || s.Decreases != 2 || s.MinRate != 1.25 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestDecreaseNeverGoesBelowTheFloor(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 30 }) // R0 = floor
	for range 5 {
		clk.Advance(time.Second)
		s := acquire(t, l, "UpdateAlias")
		l.Report("UpdateAlias", s, throttle())
	}
	if r := l.Rate(ClassControl); r != DefaultControlFloor {
		t.Fatalf("rate = %v, want the floor %v", r, DefaultControlFloor)
	}
}

func TestAdditiveIncreaseEarnedByQuietTimeAndUseUpToTheCap(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 30 }) // R0 = 0.5, +0.25 per 5s
	use := func(d time.Duration) {
		end := clk.Now().Add(d)
		for clk.Now().Before(end) {
			acquire(t, l, "GetAlias")
		}
	}
	use(5 * time.Second)
	if r := l.Rate(ClassControl); r != 0.75 {
		t.Fatalf("after 5s of use rate = %v, want 0.75", r)
	}
	use(5 * time.Second)
	if r := l.Rate(ClassControl); r != 1 {
		t.Fatalf("after 10s of use rate = %v, want 1", r)
	}
	// A throttle restarts the quiet period.
	s := acquire(t, l, "GetAlias")
	l.Report("GetAlias", s, throttle())
	if r := l.Rate(ClassControl); r != 0.5 {
		t.Fatalf("after the throttle rate = %v, want 0.5", r)
	}
	// Long, heavy use reaches the cap and stays there.
	use(10 * time.Minute)
	if r := l.Rate(ClassControl); r != DefaultControlCap {
		t.Fatalf("rate = %v, want the cap %v", r, DefaultControlCap)
	}
}

func TestNoIncreaseWhenTheLimiterIsNotUsed(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 30 })
	acquire(t, l, "GetAlias")
	clk.Advance(10 * time.Minute) // a canary hold: nobody calls
	if r := l.Rate(ClassControl); r != 0.5 {
		t.Fatalf("an idle limiter grew to %v", r)
	}
	// Disabled utilization check: it does grow.
	l2, clk2 := newLimiter(t, func(c *Config) { c.ParallelDeploys = 30; c.MinUtilization = -1 })
	acquire(t, l2, "GetAlias")
	clk2.Advance(20 * time.Second)
	if r := l2.Rate(ClassControl); r != 1.5 {
		t.Fatalf("without the check rate = %v, want 1.5", r)
	}
}

func TestRetryAfterPausesTheClass(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 1 }) // R0 = 10
	s := acquire(t, l, "UpdateAlias")
	l.Report("UpdateAlias", s, throttleAfter("3"))
	before := clk.Now()
	acquire(t, l, "UpdateAlias")
	if got := clk.Now().Sub(before); got < 3*time.Second {
		t.Fatalf("waited %v after Retry-After 3", got)
	}
	// Other classes are not paused.
	before = clk.Now()
	acquire(t, l, "GetFunction")
	if got := clk.Now().Sub(before); got != 0 {
		t.Fatalf("GetFunction waited %v for a control plane pause", got)
	}
	if s := l.Stats().Control; s.Holds != 1 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestRetryAfterIsCapped(t *testing.T) {
	l, clk := newLimiter(t, nil)
	s := acquire(t, l, "UpdateAlias")
	l.Report("UpdateAlias", s, throttleAfter("86400"))
	before := clk.Now()
	acquire(t, l, "UpdateAlias")
	if got := clk.Now().Sub(before); got != DefaultMaxHold {
		t.Fatalf("waited %v, want the cap %v", got, DefaultMaxHold)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	hdr := func(v string) error {
		h := http.Header{}
		h.Set("Retry-After", v)
		return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 429, Header: h}},
			Err:      errors.New("Too Many Requests"),
		}}
	}
	for _, tc := range []struct {
		name string
		err  error
		want time.Duration
		ok   bool
	}{
		{"sdk field", throttleAfter("2"), 2 * time.Second, true},
		{"sdk field fractional", throttleAfter("0.5"), 500 * time.Millisecond, true},
		{"header seconds", hdr("7"), 7 * time.Second, true},
		{"header date in the past", hdr("Wed, 21 Oct 2015 07:28:00 GMT"), 0, true},
		{"wrapped", errors.Join(errors.New("x"), throttleAfter("4")), 4 * time.Second, true},
		{"none", throttle(), 0, false},
		{"garbage", throttleAfter("soon"), 0, false},
		{"not a throttle at all", errors.New("boom"), 0, false},
	} {
		got, ok := RetryAfter(tc.err)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: RetryAfter = %v, %v; want %v, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
	if !IsThrottle(hdr("1")) {
		t.Error("an HTTP 429 is a throttle")
	}
}

func TestWhatIsAThrottle(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"TooManyRequestsException", throttle(), true},
		{"ThrottlingException", &stubAPIError{code: "ThrottlingException"}, true},
		{"wrapped", errors.Join(errors.New("ctx"), throttle()), true},
		{"ResourceConflictException is not", &types.ResourceConflictException{Message: aws.String("busy")}, false},
		{"ServiceException is not", &types.ServiceException{Message: aws.String("x")}, false},
		{"not found is not", &types.ResourceNotFoundException{Message: aws.String("x")}, false},
		{"context canceled is not", context.Canceled, false},
		{"nil", nil, false},
	} {
		if got := IsThrottle(tc.err); got != tc.want {
			t.Errorf("%s: IsThrottle = %v, want %v", tc.name, got, tc.want)
		}
	}
}

type stubAPIError struct{ code string }

func (e *stubAPIError) Error() string                 { return e.code }
func (e *stubAPIError) ErrorCode() string             { return e.code }
func (e *stubAPIError) ErrorMessage() string          { return "" }
func (e *stubAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

func TestConflictAndOtherErrorsDoNotSlowTheProcess(t *testing.T) {
	l, clk := newLimiter(t, nil)
	for _, err := range []error{
		&types.ResourceConflictException{Message: aws.String("The operation cannot be performed at this time")},
		&types.ResourceNotFoundException{Message: aws.String("x")},
		errors.New("boom"),
		context.DeadlineExceeded,
	} {
		s := acquire(t, l, "UpdateFunctionCode")
		l.Report("UpdateFunctionCode", s, err)
	}
	clk.Advance(time.Second)
	if st := l.Stats().Control; st.Rate != DefaultControlCap || st.Throttles != 0 || st.Decreases != 0 || st.Holds != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestClassesAreSeparateBuckets(t *testing.T) {
	for op, want := range map[string]Class{
		"UpdateFunctionCode": ClassControl, "UpdateFunctionConfiguration": ClassControl, "PublishVersion": ClassControl,
		"GetAlias": ClassControl, "UpdateAlias": ClassControl, "CreateAlias": ClassControl,
		"GetFunctionConfiguration": ClassControl, "ListVersionsByFunction": ClassControl, "ListAliases": ClassControl,
		"ListTags": ClassControl, "TagResource": ClassControl, "GetFunctionConcurrency": ClassControl,
		"PutFunctionConcurrency": ClassControl, "AddPermission": ClassControl, "RemovePermission": ClassControl,
		"ListEventSourceMappings": ClassControl, "CreateEventSourceMapping": ClassControl, "DeleteFunction": ClassControl,
		"GetFunction": ClassGetFunction, "GetPolicy": ClassGetPolicy, "Invoke": ClassUnlimited,
	} {
		if got := ClassOf(op); got != want {
			t.Errorf("ClassOf(%s) = %v, want %v", op, got, want)
		}
	}
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 3 })
	s := acquire(t, l, "UpdateAlias")
	l.Report("UpdateAlias", s, throttle())
	if l.Rate(ClassControl) != 2.5 || l.Rate(ClassGetFunction) != InitialRate(DefaultConfig().GetFunction, 3) || l.Rate(ClassGetPolicy) != 5 {
		t.Fatalf("rates = %v %v %v", l.Rate(ClassControl), l.Rate(ClassGetFunction), l.Rate(ClassGetPolicy))
	}
	// A GetFunction throttle moves only its own bucket.
	clk.Advance(time.Second)
	s = acquire(t, l, "GetFunction")
	l.Report("GetFunction", s, throttle())
	if l.Rate(ClassControl) != 2.5 || l.Rate(ClassGetFunction) != InitialRate(DefaultConfig().GetFunction, 3)/2 {
		t.Fatalf("rates = %v %v", l.Rate(ClassControl), l.Rate(ClassGetFunction))
	}
	// Invoke is data plane: never waits, never counted.
	before := clk.Now()
	for range 50 {
		s = acquire(t, l, "Invoke")
		l.Report("Invoke", s, throttle())
	}
	if clk.Now() != before || l.Stats().Control.Calls != 1 {
		t.Fatal("Invoke went through a bucket")
	}
}

func TestCanceledContextGivesTheSlotBack(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 15 })
	acquire(t, l, "UpdateAlias") // takes the burst
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Acquire(ctx, "UpdateAlias"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	before := clk.Now()
	acquire(t, l, "UpdateAlias")
	if got := clk.Now().Sub(before); got != time.Second {
		t.Fatalf("the canceled call took a slot: next call waited %v", got)
	}
}

func TestConfigValidationAndEnv(t *testing.T) {
	for _, mutate := range []func(*Config){
		func(c *Config) { c.ParallelDeploys = -1 },
		func(c *Config) { c.Decrease = 1.5 },
		func(c *Config) { c.Control.Floor, c.Control.Cap = 5, 2 },
		func(c *Config) { c.Burst = 0.5 },
	} {
		cfg := DefaultConfig()
		mutate(&cfg)
		if _, err := New(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%+v: err = %v", cfg, err)
		}
	}
	if _, err := New(Config{}); err != nil {
		t.Fatalf("the zero Config must be valid: %v", err)
	}
	for in, want := range map[string]int{"": 1, " 30 ": 30, "1": 1} {
		if got, err := ParseParallelDeploys(in); err != nil || got != want {
			t.Errorf("ParseParallelDeploys(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"0", "-3", "x", "2.5"} {
		if _, err := ParseParallelDeploys(in); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("ParseParallelDeploys(%q): err = %v", in, err)
		}
	}
	n, err := ParallelDeploysFromEnv(func(k string) string {
		if k != ParallelDeploysEnv {
			t.Fatalf("read %s", k)
		}
		return "12"
	})
	if err != nil || n != 12 {
		t.Fatalf("FromEnv = %d, %v", n, err)
	}
}

// stub is a Full whose used methods answer from a script; the others panic (nil embed).
type stub struct {
	Full
	mu     sync.Mutex
	errs   map[string][]error
	called map[string]int
}

func newStub() *stub { return &stub{errs: map[string][]error{}, called: map[string]int{}} }

func (s *stub) next(op string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.called[op]++
	if q := s.errs[op]; len(q) > 0 {
		s.errs[op] = q[1:]
		return q[0]
	}
	return nil
}

func (s *stub) GetFunction(context.Context, *lambda.GetFunctionInput, ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return &lambda.GetFunctionOutput{}, s.next("GetFunction")
}

func (s *stub) UpdateAlias(context.Context, *lambda.UpdateAliasInput, ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	return &lambda.UpdateAliasOutput{}, s.next("UpdateAlias")
}

func (s *stub) ListAliases(context.Context, *lambda.ListAliasesInput, ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	return &lambda.ListAliasesOutput{}, s.next("ListAliases")
}

func (s *stub) AddPermission(context.Context, *lambda.AddPermissionInput, ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	return &lambda.AddPermissionOutput{}, s.next("AddPermission")
}

func (s *stub) GetPolicy(context.Context, *lambda.GetPolicyInput, ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	return &lambda.GetPolicyOutput{}, s.next("GetPolicy")
}

func (s *stub) ListEventSourceMappings(context.Context, *lambda.ListEventSourceMappingsInput, ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return &lambda.ListEventSourceMappingsOutput{}, s.next("ListEventSourceMappings")
}

func TestDecoratorSitsInFrontOfEveryCallAndKeepsTheError(t *testing.T) {
	l, _ := newLimiter(t, func(c *Config) { c.ParallelDeploys = 3 })
	in := newStub()
	boom := throttleAfter("2")
	in.errs["UpdateAlias"] = []error{boom}
	c := Wrap(l, in)

	if _, err := c.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{}); err != boom {
		t.Fatalf("the decorator changed the error: %v", err)
	}
	if _, err := c.GetFunction(t.Context(), &lambda.GetFunctionInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListAliases(t.Context(), &lambda.ListAliasesInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AddPermission(t.Context(), &lambda.AddPermissionInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetPolicy(t.Context(), &lambda.GetPolicyInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListEventSourceMappings(t.Context(), &lambda.ListEventSourceMappingsInput{}); err != nil {
		t.Fatal(err)
	}
	st := l.Stats()
	// UpdateAlias, ListAliases, AddPermission, ListEventSourceMappings: control plane.
	if st.Control.Calls != 4 || st.GetFunction.Calls != 1 || st.GetPolicy.Calls != 1 {
		t.Fatalf("stats = %+v", st)
	}
	if st.Control.Throttles != 1 || st.Control.Holds != 1 || st.Control.Rate != 2.5 {
		t.Fatalf("the throttle of UpdateAlias was not learned: %+v", st.Control)
	}
}

func TestDecoratorDoesNotCallInnerWhenTheContextEnded(t *testing.T) {
	l, _ := newLimiter(t, nil)
	in := newStub()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Wrap(l, in).UpdateAlias(ctx, &lambda.UpdateAliasInput{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if in.called["UpdateAlias"] != 0 {
		t.Fatal("the call reached AWS with a canceled context")
	}
}

// Many workers share one limiter: -race, and the pacing holds under concurrency.
func TestConcurrentWorkersShareOneLimiter(t *testing.T) {
	l, clk := newLimiter(t, func(c *Config) { c.ParallelDeploys = 15 }) // R0 = 1/s
	in := newStub()
	c := Wrap(l, in)
	var throttled atomic.Int64
	var wg sync.WaitGroup
	start := clk.Now()
	for w := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 25 {
				if (w+i)%17 == 0 {
					in.mu.Lock()
					in.errs["UpdateAlias"] = append(in.errs["UpdateAlias"], throttle())
					in.mu.Unlock()
				}
				if _, err := c.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{}); err != nil {
					throttled.Add(1)
				}
				_, _ = c.GetFunction(t.Context(), &lambda.GetFunctionInput{})
			}
		}()
	}
	wg.Wait()
	st := l.Stats()
	if st.Control.Calls != 500 || st.GetFunction.Calls != 500 {
		t.Fatalf("calls = %+v", st)
	}
	if throttled.Load() == 0 || st.Control.Throttles != throttled.Load() {
		t.Fatalf("throttles seen %d, learned %d", throttled.Load(), st.Control.Throttles)
	}
	if st.Control.Rate < DefaultControlFloor || st.Control.Rate > DefaultControlCap {
		t.Fatalf("rate out of bounds: %v", st.Control.Rate)
	}
	// 500 control calls cannot have gone out faster than the cap allows.
	if min := time.Duration(float64(500-1) / DefaultControlCap * float64(time.Second)); clk.Now().Sub(start) < min {
		t.Fatalf("500 calls in %v, faster than the cap", clk.Now().Sub(start))
	}
}

// The limiter starts no goroutine and a canceled waiter leaves nothing behind:
// synctest fails the test if a goroutine of the bubble is still alive at its end.
func TestNoGoroutineLeak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := ForParallelDeploys(30)
		l, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		in := newStub()
		c := Wrap(l, in)
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					_, _ = c.UpdateAlias(ctx, &lambda.UpdateAliasInput{})
				}
			}()
		}
		time.Sleep(10 * time.Second) // virtual
		cancel()
		wg.Wait()
		if l.Stats().Control.Calls == 0 {
			t.Fatal("no call went through")
		}
	})
}

// stubRead answers GetAlias with the queued errors, then with success.
type stubRead struct {
	ReadAPI
	errs  []error
	calls int
}

func (s *stubRead) GetAlias(context.Context, *lambda.GetAliasInput, ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	s.calls++
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		return nil, err
	}
	return &lambda.GetAliasOutput{AliasArn: aws.String("ok")}, nil
}

// A throttled read is sent again THROUGH the limiter: every attempt is a call the limiter counts
// and learns from, the wait is at least the Retry-After, and an error that is not a throttle is not retried.
func TestReadClientRetriesAThrottleThroughTheGate(t *testing.T) {
	l, clk := newLimiter(t, nil)
	inner := &stubRead{errs: []error{throttleAfter("3"), throttle()}}
	rc := WrapReads(l, inner, ReadPolicy{Clock: clk, Rand: func() float64 { return 0 }})
	out, err := rc.GetAlias(t.Context(), &lambda.GetAliasInput{})
	if err != nil || aws.ToString(out.AliasArn) != "ok" || inner.calls != 3 {
		t.Fatalf("out %v err %v calls %d, want success on the third attempt", out, err, inner.calls)
	}
	if st := l.Stats().Control; st.Calls != 3 || st.Throttles != 2 {
		t.Fatalf("limiter saw %+v, want 3 calls and 2 throttles: the retries must go through the gate", st)
	}
	if clk.slept < 3*time.Second {
		t.Fatalf("slept %s, want at least the 3 s of Retry-After", clk.slept)
	}

	conflict := &stubRead{errs: []error{&types.ResourceConflictException{}}}
	if _, err := WrapReads(l, conflict, ReadPolicy{Clock: clk}).GetAlias(t.Context(), &lambda.GetAliasInput{}); err == nil || conflict.calls != 1 {
		t.Fatalf("a conflict is not retried: err %v calls %d", err, conflict.calls)
	}
}

// After the attempts the last throttle comes back, for the caller to fail on.
func TestReadClientGivesUpAfterItsAttempts(t *testing.T) {
	l, clk := newLimiter(t, nil)
	inner := &stubRead{}
	for range 20 {
		inner.errs = append(inner.errs, throttle())
	}
	_, err := WrapReads(l, inner, ReadPolicy{Clock: clk, Attempts: 4}).GetAlias(t.Context(), &lambda.GetAliasInput{})
	if !IsThrottle(err) || inner.calls != 4 {
		t.Fatalf("err %v calls %d, want the throttle after 4 attempts", err, inner.calls)
	}
}
