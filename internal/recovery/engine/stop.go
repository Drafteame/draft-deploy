package engine

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Stopper is the cooperative stop of one run (contract-15, "Cooperative stop"): the first lane that
// fails sets it, every other lane notices it at its next boundary. It is NOT a context cancel: a step
// already started finishes normally (its call is not aborted and its row is closed), and only the steps
// that have not written their INTENT yet, and the non-mutating waits (SleepOrStop), give way. A lost
// lease or a canceled context is the other path and does not go through here.
//
// A Stopper is safe for concurrent use. The zero value is not usable: build it with NewStopper. A nil
// *Stopper is never stopped.
type Stopper struct {
	once  sync.Once
	ch    chan struct{}
	mu    sync.Mutex
	cause error   // the first one
	all   []error // every cause, the first included
}

// NewStopper returns a Stopper that is not set.
func NewStopper() *Stopper { return &Stopper{ch: make(chan struct{})} }

// Set stops the run. The first call wins and records cause (nil is recorded as a generic stop); later
// calls only append their cause to Errors. It reports whether this call was the first.
func (s *Stopper) Set(cause error) bool {
	if cause == nil {
		cause = ErrStopped
	}
	s.mu.Lock()
	s.all = append(s.all, cause)
	first := len(s.all) == 1
	if first {
		s.cause = cause
	}
	s.mu.Unlock()
	s.once.Do(func() { close(s.ch) })
	return first
}

// Stopped reports whether the stop is set.
func (s *Stopper) Stopped() bool {
	if s == nil {
		return false
	}
	select {
	case <-s.ch:
		return true
	default:
		return false
	}
}

// Done is closed when the stop is set (nil, which never fires, for a nil Stopper).
func (s *Stopper) Done() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.ch
}

// Cause is the first cause recorded, nil while the stop is not set.
func (s *Stopper) Cause() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cause
}

// Errors joins every cause recorded, the first one first, nil while the stop is not set.
func (s *Stopper) Errors() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return errors.Join(s.all...)
}

// SleepOrStop is Clock.Sleep for a NON-MUTATING wait (a canary hold, the sleeps between health pings): it
// waits d, or returns ErrStopped as soon as stop is set, whichever comes first. It does not cancel
// the context of the caller (the sleep runs on a child context that the stop cancels), so what the caller
// does next, such as closing its step, still works. It returns ctx.Err() when ctx ends first (the lease
// path). A nil stop is plain clk.Sleep. Never use it to wait for a mutating call: those finish.
func SleepOrStop(ctx context.Context, clk Clock, stop *Stopper, d time.Duration) error {
	if stop == nil {
		return clk.Sleep(ctx, d)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if stop.Stopped() {
		return ErrStopped
	}
	sctx, cancel := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-stop.Done():
			cancel()
		case <-sctx.Done():
		}
	}()
	err := clk.Sleep(sctx, d)
	cancel()
	<-watched
	if err != nil && ctx.Err() == nil && stop.Stopped() {
		return ErrStopped
	}
	return err
}

// AbortedResult is the result of a step whose non-mutating wait was aborted by the cooperative stop (closed FAILED,
// no effect on AWS). The failure chooser of the run ignores such rows (contract-15).
const AbortedResult = `{"aborted":"stop"}`

type ignoreStopKey struct{}

// IgnoreStop returns a context whose Engine.Run does not refuse for the cooperative stop. The restore of the aliases
// after a failure runs under it: the stop that ended the forward work must not stop the undo.
func IgnoreStop(ctx context.Context) context.Context {
	return context.WithValue(ctx, ignoreStopKey{}, true)
}

func stopIgnored(ctx context.Context) bool { v, _ := ctx.Value(ignoreStopKey{}).(bool); return v }
