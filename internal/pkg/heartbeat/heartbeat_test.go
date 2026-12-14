package heartbeat

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A beat on a virtual clock: it writes one line per period of silence, never while another line was written, and adds the
// cause of the waits when there is one.
func TestBeatWritesAfterEveryQuietPeriod(t *testing.T) {
	now := time.Unix(1000, 0)
	last := now
	var lines []string
	var sleeps int
	ctx, cancel := context.WithCancel(t.Context())
	b := New(Options{
		Every: 15 * time.Second,
		Last:  func() time.Time { return last },
		Now:   func() time.Time { return now },
		Emit:  func(s string) { lines, last = append(lines, s), now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			sleeps++
			if sleeps == 3 {
				last = now.Add(d - time.Second) // another writer logged one second before the beat looks
			}
			if sleeps > 6 {
				cancel()
				return ctx.Err()
			}
			now = now.Add(d)
			return nil
		},
	})
	b.SetStatus(func() string { return "traffic swap: 22/70 aliases" })
	b.SetWaits(func() string {
		if len(lines) >= 2 {
			return "the Lambda quota: 31 throttles, rate 0.5 req/s"
		}
		return ""
	})
	b.Run(ctx)
	if len(lines) < 3 {
		t.Fatalf("lines %q", lines)
	}
	if lines[0] != "traffic swap: 22/70 aliases" {
		t.Errorf("first line %q", lines[0])
	}
	if want := "traffic swap: 22/70 aliases, waiting on the Lambda quota: 31 throttles, rate 0.5 req/s"; lines[2] != want {
		t.Errorf("third line %q, want %q", lines[2], want)
	}
}

func TestBeatSaysNothingWithoutAStatus(t *testing.T) {
	b := New(Options{})
	if got := b.Line(); got != "" {
		t.Fatalf("line %q", got)
	}
	b.SetStatus(func() string { return "publish: 3/70 functions" })
	if got := b.Line(); !strings.HasPrefix(got, "publish: 3/70") || strings.Contains(got, "waiting") {
		t.Fatalf("line %q", got)
	}
}
