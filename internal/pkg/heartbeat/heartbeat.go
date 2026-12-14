// Package heartbeat keeps a long deploy from looking stuck: when nothing has been logged for Every, it writes one line with
// what the deploy is doing now (the phase and its counters) and, when something holds it back, what it waits for and why.
//
// The deploy sets the status of the phase it is in (SetStatus) and the cause of the waits (SetWaits); the Beat only reads
// them. "Nothing was logged" is measured on the log itself (log.LastWrite), so a line of any other writer resets the clock.
package heartbeat

import (
	"context"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

// DefaultEvery is the longest the log stays silent while a deploy is running.
const DefaultEvery = 15 * time.Second

// Beat is one heartbeat. The zero value is not usable: see New.
type Beat struct {
	every time.Duration
	// last, now, sleep and emit are the clock and the log of the beat; tests replace them.
	last  func() time.Time
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	emit  func(string)

	mu     sync.Mutex
	status func() string
	waits  func() string
}

// Options replace the parts of a Beat. A nil field takes the production value.
type Options struct {
	Every time.Duration
	Last  func() time.Time
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
	Emit  func(string)
}

// New builds a Beat that writes to the process log.
func New(o Options) *Beat {
	b := &Beat{every: o.Every, last: o.Last, now: o.Now, sleep: o.Sleep, emit: o.Emit}
	if b.every <= 0 {
		b.every = DefaultEvery
	}
	if b.last == nil {
		b.last = log.LastWrite
	}
	if b.now == nil {
		b.now = time.Now
	}
	if b.sleep == nil {
		b.sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if b.emit == nil {
		b.emit = func(s string) { log.Info(s) }
	}
	return b
}

// SetStatus sets what the deploy is doing: the phase and its counters, as one line. nil: nothing to say.
func (b *Beat) SetStatus(f func() string) {
	b.mu.Lock()
	b.status = f
	b.mu.Unlock()
}

// SetWaits sets the cause of the waits: "" while nothing holds the deploy back.
func (b *Beat) SetWaits(f func() string) {
	b.mu.Lock()
	b.waits = f
	b.mu.Unlock()
}

// Line is the heartbeat line now: the status, then the cause of the waits when there is one. "" when there is no status.
func (b *Beat) Line() string {
	b.mu.Lock()
	st, w := b.status, b.waits
	b.mu.Unlock()
	if st == nil {
		return ""
	}
	line := st()
	if line == "" {
		return ""
	}
	if w != nil {
		if cause := w(); cause != "" {
			line += ", waiting on " + cause
		}
	}
	return line
}

// Run beats until ctx ends: whenever Every has passed since the last line of the log, it writes the heartbeat line.
func (b *Beat) Run(ctx context.Context) {
	for ctx.Err() == nil {
		wait := b.every - b.now().Sub(b.last())
		if wait <= 0 {
			wait = b.every
			if line := b.Line(); line != "" {
				b.emit(line)
			} else {
				wait = b.every / 3 // nothing to say yet: look again soon, so the first status is not missed for a whole period
			}
		}
		if b.sleep(ctx, wait) != nil {
			return
		}
	}
}

var (
	curMu sync.Mutex
	cur   = New(Options{})
)

// Use makes b the beat the package functions drive, and returns what restores the previous one (tests).
func Use(b *Beat) (restore func()) {
	curMu.Lock()
	prev := cur
	cur = b
	curMu.Unlock()
	return func() {
		curMu.Lock()
		cur = prev
		curMu.Unlock()
	}
}

func current() *Beat {
	curMu.Lock()
	defer curMu.Unlock()
	return cur
}

// SetStatus sets the status of the current beat.
func SetStatus(f func() string) { current().SetStatus(f) }

// SetWaits sets the waits of the current beat.
func SetWaits(f func() string) { current().SetWaits(f) }

// Start runs the current beat in the background and returns what stops it.
func Start(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	b := current()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
		b.SetStatus(nil)
		b.SetWaits(nil)
	}
}
