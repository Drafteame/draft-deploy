package ratelimit

import (
	"context"
	"errors"
	"testing"
	"time"
)

// sharedLimiter builds a limiter whose local control bucket is far faster than the
// shared one, so the shared bucket is what paces the calls in these tests.
func sharedLimiter(t *testing.T, clk *fakeClock) *Limiter {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Clock = clk
	cfg.Control = ClassConfig{Quota: 100, Floor: 1, Cap: 100, Step: 1}
	l, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestMemSharedWaitsOnlyAfterBurst(t *testing.T) {
	clk := newClock()
	m := NewMemShared(clk, 10, 2) // 10 req/s, burst 2
	var got []time.Duration
	for range 4 {
		w, err := m.Take(context.Background(), ClassControl)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, w)
	}
	want := []time.Duration{0, 0, 100 * time.Millisecond, 200 * time.Millisecond}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("take %d: wait = %v, want %v (all %v)", i, got[i], want[i], got)
		}
	}
}

func TestMemSharedOtherClassesAreNotShared(t *testing.T) {
	clk := newClock()
	m := NewMemShared(clk, 1, 1)
	for range 5 {
		if w, _ := m.Take(context.Background(), ClassGetFunction); w != 0 {
			t.Fatalf("GetFunction waited %v on the control bucket", w)
		}
	}
}

func TestMemSharedPauseHoldsEveryTake(t *testing.T) {
	clk := newClock()
	m := NewMemShared(clk, 100, 100)
	if err := m.Pause(context.Background(), ClassControl, clk.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	w, _ := m.Take(context.Background(), ClassControl)
	if w != time.Second {
		t.Fatalf("wait under a pause = %v, want 1s", w)
	}
}

func TestSharedBucketPacesProcessesTogether(t *testing.T) {
	clk := newClock()
	shared := NewMemShared(clk, 10, 1) // the account-wide bucket: 10 req/s, no burst
	a, b := sharedLimiter(t, clk), sharedLimiter(t, clk)
	a.SetShared(shared)
	b.SetShared(shared)
	ctx := context.Background()
	for range 5 {
		if _, err := a.Acquire(ctx, "GetAlias"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Acquire(ctx, "GetAlias"); err != nil {
			t.Fatal(err)
		}
	}
	// 10 calls through a 10 req/s bucket with burst 1: the last one waits 900 ms.
	// Both processes use the same clock, so the total sleep is the time the release took.
	if clk.slept < 850*time.Millisecond || clk.slept > 1000*time.Millisecond {
		t.Fatalf("total wait = %v, want about 900ms", clk.slept)
	}
}

func TestSharedFailureFallsBackToLocal(t *testing.T) {
	clk := newClock()
	l := sharedLimiter(t, clk)
	l.SetShared(failingShared{})
	if _, err := l.Acquire(context.Background(), "GetAlias"); err != nil {
		t.Fatalf("Acquire with a failing shared bucket = %v, want nil (local decides)", err)
	}
}

func TestSharedCanceledContextStillReturns(t *testing.T) {
	clk := newClock()
	l := sharedLimiter(t, clk)
	l.SetShared(NewMemShared(clk, 1, 1))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.Acquire(ctx, "GetAlias"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire on a canceled context = %v, want context.Canceled", err)
	}
}

func TestSharedReceivesRetryAfterPause(t *testing.T) {
	clk := newClock()
	rec := &recordingShared{now: clk.Now()}
	l := sharedLimiter(t, clk)
	l.SetShared(rec)
	l.Report("UpdateFunctionCode", clk.Now(), throttleAfter("3"))
	if rec.pausedFor != 3*time.Second {
		t.Fatalf("pause = %v, want 3s", rec.pausedFor)
	}
	if rec.class != ClassControl {
		t.Fatalf("pause class = %v, want control", rec.class)
	}
}

func TestSharedNotUsedForOtherClasses(t *testing.T) {
	clk := newClock()
	rec := &recordingShared{}
	l := sharedLimiter(t, clk)
	l.SetShared(rec)
	if _, err := l.Acquire(context.Background(), "GetFunction"); err != nil {
		t.Fatal(err)
	}
	l.Report("GetFunction", clk.Now(), throttleAfter("2"))
	if rec.takes != 0 || rec.pauses != 0 {
		t.Fatalf("shared used for GetFunction: takes=%d pauses=%d", rec.takes, rec.pauses)
	}
}

type failingShared struct{}

func (failingShared) Take(context.Context, Class) (time.Duration, error) {
	return 0, errors.New("dynamodb: throttled")
}
func (failingShared) Pause(context.Context, Class, time.Time) error {
	return errors.New("dynamodb: throttled")
}

type recordingShared struct {
	takes, pauses int
	class         Class
	pausedFor     time.Duration
	now           time.Time
}

func (r *recordingShared) Take(context.Context, Class) (time.Duration, error) {
	r.takes++
	return 0, nil
}

func (r *recordingShared) Pause(_ context.Context, c Class, until time.Time) error {
	r.pauses++
	r.class = c
	r.pausedFor = until.Sub(r.now)
	return nil
}
