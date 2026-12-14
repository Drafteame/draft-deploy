package telemetry

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// The deploy span covers the whole deploy, from the moment the command starts,
// but it can only be opened once the run knows its state (the idempotent
// request, the link to the first run), which is after the preflight and the
// package. WithEarly marks the start and EarlyPhase records what ran before,
// so StartRun can open deploy at the real start and add the phases that
// already finished as children, with their own start and end.
type earlyKey struct{}

type early struct {
	mu     sync.Mutex
	start  time.Time
	phases []earlyPhase
	used   bool
}

type earlyPhase struct {
	name       SpanName
	start, end time.Time
	kv         []attribute.KeyValue
}

// WithEarly marks now as the start of the deploy that StartRun opens from the
// returned context. Calling it twice keeps the first mark.
func WithEarly(ctx context.Context) context.Context {
	if earlyFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, earlyKey{}, &early{start: time.Now()})
}

func earlyFrom(ctx context.Context) *early {
	e, _ := ctx.Value(earlyKey{}).(*early)
	return e
}

// EarlyPhase records a phase of the deploy that finished before the run
// started (deploy.preflight, deploy.package). It does nothing without
// WithEarly, and after the run started.
func EarlyPhase(ctx context.Context, name SpanName, start, end time.Time, parts ...Attributer) {
	defer func() { _ = recover() }()
	e := earlyFrom(ctx)
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.used {
		return
	}
	e.phases = append(e.phases, earlyPhase{name: name, start: start, end: end, kv: collect(parts)})
}

// take hands the mark and the phases to the run, once.
func (e *early) take() (time.Time, []earlyPhase) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.used {
		return time.Time{}, nil
	}
	e.used = true
	return e.start, e.phases
}

// emit exports the phases that finished before the run as children of the run
// span in ctx.
func emitEarly(ctx context.Context, phases []earlyPhase) {
	for _, p := range phases {
		_, sp := startSpan(ctx, p.name, trace.WithTimestamp(p.start))
		safeSet(sp, p.kv)
		sp.End(trace.WithTimestamp(p.end))
	}
}

// AliasAtHundred records that an alias reached 100% of its new version (a
// forward move that was confirmed). The latest one of a deploy that succeeds
// is the moment the deploy is live (see FinishRun).
func AliasAtHundred(ctx context.Context) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	st.liveAt = time.Now()
	st.mu.Unlock()
}
