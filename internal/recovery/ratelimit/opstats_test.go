package ratelimit

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
)

func statsOf(t *testing.T, l *Limiter, op string) OpStats {
	t.Helper()
	for _, s := range l.OpStats() {
		if s.Op == op {
			return s
		}
	}
	t.Fatalf("no stats for %s in %v", op, l.OpStats())
	return OpStats{}
}

// The counters match the injected faults exactly: calls count every attempt, throttled every 429, retries
// the attempts of the retry of Wrap, and waited the backoff slept plus the pacing slept (each clock apart).
func TestOpStatsMatchTheInjectedFaults(t *testing.T) {
	l, pace := newLimiter(t, nil)
	retry := newClock()
	pol := ReadPolicy{Clock: retry, Rand: func() float64 { return 0 }} // equal jitter at its floor: 100ms, 200ms, ...
	in := newScripted()
	in.errs["GetAlias"] = []error{throttle(), throttle(), throttleAfter("3")} // 100ms, 200ms, max(400ms, 3s)
	in.errs["UpdateAlias"] = []error{throttle()}                              // a write: one attempt, no retry
	c := Wrap(l, in, WithReadPolicy(pol))

	if _, err := c.GetAlias(t.Context(), &lambda.GetAliasInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{}); !IsThrottle(err) {
		t.Fatalf("UpdateAlias err = %v", err)
	}
	if _, err := c.PublishVersion(t.Context(), &lambda.PublishVersionInput{}); err != nil {
		t.Fatal(err)
	}

	ga := statsOf(t, l, "GetAlias")
	if ga.Calls != 4 || ga.Throttled != 3 || ga.Retries != 3 {
		t.Fatalf("GetAlias = %+v, want calls=4 throttled=3 retries=3", ga)
	}
	if want := 100*time.Millisecond + 200*time.Millisecond + 3*time.Second; retry.slept != want {
		t.Fatalf("backoff slept %s, want %s", retry.slept, want)
	}
	ua := statsOf(t, l, "UpdateAlias")
	if ua.Calls != 1 || ua.Throttled != 1 || ua.Retries != 0 {
		t.Fatalf("UpdateAlias = %+v, want calls=1 throttled=1 retries=0", ua)
	}
	pv := statsOf(t, l, "PublishVersion")
	if pv.Calls != 1 || pv.Throttled != 0 || pv.Retries != 0 {
		t.Fatalf("PublishVersion = %+v, want a clean single call", pv)
	}
	var total time.Duration
	for _, s := range l.OpStats() {
		total += s.Waited
	}
	if want := retry.slept + pace.slept; total != want {
		t.Fatalf("waited %s in total, want backoff %s + pacing %s", total, retry.slept, pace.slept)
	}
	if ga.Waited < retry.slept {
		t.Fatalf("GetAlias waited %s, less than its backoff %s", ga.Waited, retry.slept)
	}
	want := "limiter-summary api=GetAlias calls=4 throttled=3 retries=3 waitedSeconds="
	if got := ga.Line(); got[:len(want)] != want {
		t.Fatalf("line = %q, want prefix %q", got, want)
	}
}

func TestOpStatsOfAFaultFreeRunHaveNoThrottles(t *testing.T) {
	l, _ := newLimiter(t, func(c *Config) { c.Burst = 100 })
	c := Wrap(l, newScripted())
	for range 3 {
		if _, err := c.GetAlias(t.Context(), &lambda.GetAliasInput{}); err != nil {
			t.Fatal(err)
		}
	}
	if s := statsOf(t, l, "GetAlias"); s.Calls != 3 || s.Throttled != 0 || s.Retries != 0 || s.Waited != 0 {
		t.Fatalf("GetAlias = %+v, want calls=3 and nothing else", s)
	}
	if got := l.Summary(); len(got) != 1 || got[0] != "limiter-summary api=GetAlias calls=3 throttled=0 retries=0 waitedSeconds=0.0" {
		t.Fatalf("summary = %q", got)
	}
}

// MergeOpStats adds the counters of a replaced limiter to the new one's.
func TestMergeOpStatsAddsLimiters(t *testing.T) {
	var ls []*Limiter
	for range 2 {
		l, _ := newLimiter(t, nil)
		if _, err := Wrap(l, newScripted()).GetAlias(t.Context(), &lambda.GetAliasInput{}); err != nil {
			t.Fatal(err)
		}
		ls = append(ls, l)
	}
	if got := MergeOpStats(ls...); len(got) != 1 || got[0].Calls != 2 {
		t.Fatalf("merged = %+v, want one GetAlias with calls=2", got)
	}
}

// The counters are safe for concurrent use (run with -race).
func TestOpStatsAreGoroutineSafe(t *testing.T) {
	l, _ := newLimiter(t, func(c *Config) { c.Burst = 1000 })
	c := Wrap(l, okPublisher{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_, _ = c.PublishVersion(t.Context(), &lambda.PublishVersionInput{})
				_ = l.OpStats()
			}
		}()
	}
	wg.Wait()
	if s := statsOf(t, l, "PublishVersion"); s.Calls != 400 {
		t.Fatalf("calls = %d, want 400", s.Calls)
	}
}

// okPublisher answers every PublishVersion; unlike scripted it keeps no state, so goroutines may share it.
type okPublisher struct{ Full }

func (okPublisher) PublishVersion(context.Context, *lambda.PublishVersionInput, ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	return &lambda.PublishVersionOutput{}, nil
}
