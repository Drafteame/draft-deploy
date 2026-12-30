package ratelimit

import (
	"strings"
	"testing"
)

// Calls are counted per operation and per phase named by the context; an unnamed call is "other".
func TestPhaseLinesCountCallsPerOperationAndPhase(t *testing.T) {
	l, _ := newLimiter(t, nil)
	observe := WithPhase(t.Context(), "observe")
	for range 3 {
		if _, err := l.Acquire(observe, "GetAlias"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.Acquire(t.Context(), "GetAlias"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Acquire(WithPhase(t.Context(), "finalize"), "GetFunction"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(PhaseLines(l), "\n")
	want := "limiter-phase api=GetAlias phase=observe calls=3\n" +
		"limiter-phase api=GetAlias phase=other calls=1\n" +
		"limiter-phase api=GetFunction phase=finalize calls=1"
	if got != want {
		t.Fatalf("PhaseLines =\n%s\nwant\n%s", got, want)
	}
}

// The rate line says the rate the class started with and the one it ended with.
func TestRateLinesShowInitialAndFinalRate(t *testing.T) {
	l, pace := newLimiter(t, func(c *Config) { c.ParallelDeploys = 30 })
	// 15 / 30 = 0.5 req/s, the floor of the control class.
	if got := l.Stats().Control.Initial; got != 0.5 {
		t.Fatalf("initial control rate = %v, want 0.5", got)
	}
	// Each 5 s period the class is used at least at half its rate (3 calls, rate 0.5): the increase is earned.
	for range 10 {
		for range 3 {
			acquire(t, l, "GetAlias")
		}
		pace.Advance(DefaultIncreaseEvery)
	}
	lines := RateLines(l)
	var control string
	for _, s := range lines {
		if strings.Contains(s, "class=control ") {
			control = s
		}
	}
	if !strings.Contains(control, "initial=0.50") || strings.Contains(control, "final=0.50") {
		t.Fatalf("control line = %q, want initial=0.50 and a final rate above it", control)
	}
}
