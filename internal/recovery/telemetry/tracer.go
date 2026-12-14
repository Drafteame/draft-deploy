package telemetry

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// tracerFor resolves the tracer for work that hangs from ctx.
//
// If ctx carries a recording span, its own TracerProvider is used: a test that
// builds a provider (telemetrytest.NewRecorder) and puts a root span in ctx
// captures everything below it without touching the global provider, so tests
// can run in parallel. Otherwise the global provider is used, which in
// production is the one #23 installs and without #23 is a no-op.
//
// A non-recording span is skipped on purpose: a remote parent extracted from
// TRACEPARENT carries a valid span context but a no-op provider, and using it
// would silence the real global provider.
func tracerFor(ctx context.Context) trace.Tracer {
	if sp := trace.SpanFromContext(ctx); sp.IsRecording() {
		return sp.TracerProvider().Tracer(TracerName)
	}
	return otel.GetTracerProvider().Tracer(TracerName)
}

func startSpan(ctx context.Context, name SpanName, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return tracerFor(ctx).Start(ctx, name.s, opts...)
}

// noopEnd is returned when nothing is recording: ending costs nothing.
func noopEnd(error) {}

// newEnd builds the end function of a span. It is safe to call twice (the
// first call wins), safe to defer during a panic and safe with a canceled
// context (it never uses one); it always ends the span.
//
// Deferred directly (defer end(nil)), it also notices a panic: it marks the
// span as failed with the panic value, ends it and panics again with the same
// value, so the program behaves as it would without telemetry.
func newEnd(span trace.Span, pre ...func()) func(error) {
	if !span.IsRecording() {
		return noopEnd
	}
	var once sync.Once
	return func(err error) {
		r := recover() // only effective when end itself is the deferred function
		once.Do(func() {
			defer func() { _ = recover() }() // telemetry never fails the caller
			for _, f := range pre {
				f()
			}
			if r != nil {
				SetError(span, panicError{r})
			} else if err != nil {
				SetError(span, err)
			}
			span.End()
		})
		if r != nil {
			panic(r)
		}
	}
}

type panicError struct{ v any }

func (p panicError) Error() string { return "panic: " + sprint(p.v) }

// Start opens a span of the catalog under the span in ctx and returns the
// context to pass to children and the function that ends it:
//
//	ctx, end := telemetry.Start(ctx, telemetry.SpanPlan)
//	defer end(nil)            // or end(err) at the return that fails
//
// parts are catalog attributes (Attr or an Info struct). Use StartRun,
// StartStep and Phase for run, step and phase spans.
func Start(ctx context.Context, name SpanName, parts ...Attributer) (rctx context.Context, rend func(error)) {
	rctx, rend = ctx, noopEnd
	defer func() { _ = recover() }() // telemetry never fails the caller
	if st := runStateFrom(ctx); st != nil && st.ph != nil {
		if _, ok := foldTarget(name); ok || name == SpanLeaseRenew || name == SpanValidate {
			return st.ph.startFolded(ctx, name, parts)
		}
		if trace.SpanFromContext(ctx) == st.span { // nothing hangs directly from the run span
			ctx = st.ph.into(ctx, st.ph.route(phasePrepare), "")
		}
	}
	c, sp := startSpan(ctx, name)
	rctx = c
	if !sp.IsRecording() {
		return rctx, noopEnd
	}
	rend = newEnd(sp) // the span can always be ended from here on
	safeSet(sp, collect(parts))
	return rctx, rend
}

// safeSet sets attributes and never panics.
func safeSet(sp trace.Span, kv []attribute.KeyValue) {
	defer func() { _ = recover() }()
	sp.SetAttributes(kv...)
}

type runKey struct{}

// runState is shared by every context below deploy, so the common
// attributes can grow as the run learns them (lease epoch, closed generation).
type runState struct {
	mu   sync.Mutex
	span trace.Span
	info RunInfo
	ph   *phaseSet // nil in DetailFull and for commands without steps

	start  time.Time // when the deploy started (see WithEarly)
	liveAt time.Time // the latest alias that reached 100% (AliasAtHundred); zero when none did
}

func runStateFrom(ctx context.Context) *runState {
	st, _ := ctx.Value(runKey{}).(*runState)
	return st
}

// StartRun opens deploy, the span of one run of an operation.
//
// previousTraceParent is Op.TraceParent, the traceparent of the FIRST run of
// the operation (empty on that first run). When valid, the new run gets a span
// link to it and is marked deploy.resumed=true. The first run stores
// TraceParent(ctx) in Op.TraceParent; later runs never overwrite it.
func StartRun(ctx context.Context, info RunInfo, previousTraceParent string) (rctx context.Context, rend func(error)) {
	rctx, rend = ctx, noopEnd
	defer func() { _ = recover() }()
	var opts []trace.SpanStartOption
	if link, ok := LinkFromTraceParent(previousTraceParent); ok {
		opts = append(opts, trace.WithLinks(link))
		info.Resumed = true
	}
	if info.ToolVersion == "" {
		info.ToolVersion = ToolVersion()
	}
	start := time.Now()
	var before []earlyPhase
	if e := earlyFrom(ctx); e != nil && phasesFor(info.Command) {
		if s, p := e.take(); !s.IsZero() {
			start, before = s, p
		}
	}
	opts = append(opts, trace.WithTimestamp(start))
	c, sp := startSpan(ctx, SpanRun, opts...)
	rctx = c
	if !sp.IsRecording() {
		return rctx, noopEnd
	}
	safeSet(sp, collect([]Attributer{info}))
	emitEarly(c, before)
	st := &runState{span: sp, info: info, start: start}
	rctx = context.WithValue(c, runKey{}, st)
	if detailOf(ctx) == DetailPhases && phasesFor(info.Command) {
		st.ph, rctx = newPhaseSet(rctx)
		rend = newEnd(sp, func() { st.ph.endAll(sp) })
	} else {
		rend = newEnd(sp)
	}
	return rctx, rend
}

// UpdateRun adds what the run learned after it started (non-zero fields only)
// to deploy, and to every step started afterwards. Steps already started
// keep what they copied. It does nothing outside a run.
func UpdateRun(ctx context.Context, info RunInfo) {
	defer func() { _ = recover() }() // first: a nil ctx must not panic either
	st := runStateFrom(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	st.info.merge(info)
	kv := collect([]Attributer{st.info})
	st.mu.Unlock()
	st.span.SetAttributes(kv...)
}

// FinishRun writes deploy.outcome and the block reason on deploy. Call it
// before ending the run.
func FinishRun(ctx context.Context, res RunResult) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	opID := st.info.OpID
	liveAt, start := st.liveAt, st.start
	st.mu.Unlock()
	st.span.SetAttributes(collect([]Attributer{attrs(res.attrs(opID))})...)
	// Live only when the deploy got there: a rollback, a block or a failure puts neither the attribute nor the event.
	if res.Outcome == OutcomeSucceeded && !liveAt.IsZero() && !liveAt.Before(start) {
		st.span.SetAttributes(AttrTimeToLiveMS.Int64(liveAt.Sub(start).Milliseconds()))
		st.span.AddEvent(EventLive.s, trace.WithTimestamp(liveAt))
	}
}

// ErrorInfo is what a deploy that did not succeed tells the developer (the outcome catalog): deploy.error.*.
type ErrorInfo struct{ ID, Title, Action string }

// Attrs implements Attributer.
func (e ErrorInfo) Attrs() []Attr {
	var b builder
	b.str(AttrDeployErrorID, e.ID)
	b.str(AttrDeployErrorTitle, e.Title)
	b.str(AttrDeployErrorAction, e.Action)
	return b
}

// BusyWaitInfo is what deploy.busy_wait measured: how long --wait-busy waited for the lease.
type BusyWaitInfo struct{ Waited time.Duration }

// Attrs implements Attributer.
func (b BusyWaitInfo) Attrs() []Attr {
	var bl builder
	bl.add(num(AttrBusyWaitedS, int64(b.Waited/time.Second)))
	return bl
}

// SetRunError writes deploy.error.* on the run span. Call it before the run ends; it does nothing outside a run.
func SetRunError(ctx context.Context, e ErrorInfo) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil {
		return
	}
	st.span.SetAttributes(collect([]Attributer{e})...)
}

type attrs []Attr

func (a attrs) Attrs() []Attr { return a }

// StartStep opens recovery.step, one per step, with the step identity and a
// copy of the common attributes of the run in ctx.
func StartStep(ctx context.Context, step StepInfo) (rctx context.Context, rend func(error)) {
	rctx, rend = ctx, noopEnd
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st != nil && st.ph != nil {
		return st.ph.startStep(ctx, step)
	}
	rctx, sp := startSpan(ctx, SpanStep)
	if !sp.IsRecording() {
		return rctx, noopEnd
	}
	rend = newEnd(sp)
	kv := collect([]Attributer{step})
	if st != nil {
		st.mu.Lock()
		info := st.info
		st.mu.Unlock()
		kv = append(kv, collect([]Attributer{info})...)
	}
	safeSet(sp, kv)
	return rctx, rend
}

// PhaseName is one of the four phases of a step.
type PhaseName struct{ span SpanName }

// Phases of recovery.step.
var (
	PhaseIntent  = PhaseName{SpanStepIntent}  // INTENT write in DynamoDB
	PhaseWait    = PhaseName{SpanStepWait}    // polling until Lambda finishes updating
	PhaseVerify  = PhaseName{SpanStepVerify}  // read AWS after UNKNOWN or on resume
	PhaseConfirm = PhaseName{SpanStepConfirm} // CONFIRMED or FAILED write in DynamoDB
)

// Phase opens a phase span under the step in ctx.
func Phase(ctx context.Context, p PhaseName, parts ...Attributer) (context.Context, func(error)) {
	if f := foldFrom(ctx); f != nil { // the phase model: the step is not a span, so neither are its phases
		Annotate(ctx, parts...)
		return ctx, noopEnd
	}
	return Start(ctx, p.span, parts...)
}

// Annotate adds catalog attributes to the span in ctx (for example the
// StepResult just before ending a step). It does nothing when no span is
// recording.
func Annotate(ctx context.Context, parts ...Attributer) {
	sp := trace.SpanFromContext(ctx)
	if !sp.IsRecording() {
		return
	}
	defer func() { _ = recover() }()
	if f := foldFrom(ctx); f != nil { // totals of the steps, not the last step's value
		rest := parts[:0:0]
		for _, p := range parts {
			if r, ok := p.(StepResult); ok {
				f.addResult(r)
				continue
			}
			rest = append(rest, p)
		}
		parts = rest
		f.set(collect(parts))
		return
	}
	sp.SetAttributes(collect(parts)...)
}

// Event records a catalog event on the span in ctx. Use an event for each
// occurrence of something that repeats (every retry); keep the aggregate in an
// attribute too.
func Event(ctx context.Context, name EventName, parts ...Attributer) {
	sp := trace.SpanFromContext(ctx)
	if !sp.IsRecording() {
		return
	}
	defer func() { _ = recover() }()
	sp.AddEvent(name.s, trace.WithAttributes(collect(parts)...))
}

// EndWith adapts end to a named error return, the recommended pattern:
//
//	func (e *Engine) run(ctx context.Context) (err error) {
//		ctx, end := telemetry.StartStep(ctx, info)
//		defer telemetry.EndWith(end, &err)()
//		...
//	}
//
// ANTI-PATTERN: `defer telemetry.EndWith(end, &err)` without the final () compiles,
// defers only the construction of the closure and never ends the span (it leaks
// and is never exported). A repository test (TestNoDeferEndWithWithoutCall) fails
// on it.
//
// The span ends with whatever err holds when the function returns, so no return
// path can forget end(err). It also notices a panic (marks the span, ends it
// and panics again with the same value). It must be deferred directly, as
// shown: wrapped in another deferred closure, recover cannot see the panic and
// the span ends without the panic mark.
func EndWith(end func(error), errp *error) func() {
	return func() {
		if end == nil {
			end = noopEnd
		}
		if r := recover(); r != nil {
			end(panicError{r})
			panic(r)
		}
		var err error
		if errp != nil {
			err = *errp
		}
		end(err)
	}
}

// ObserveRetry records that the plan observed the functions again after waiting `wait` because they were still updating: it
// counts into observe.retries and observe.wait_ms of the phase it happens in.
func ObserveRetry(ctx context.Context, wait time.Duration) {
	defer func() { _ = recover() }()
	st := runStateFrom(ctx)
	if st == nil || st.ph == nil {
		return
	}
	n := st.ph.route(phasePrepare)
	st.ph.mu.Lock()
	n.observeRetries++
	n.observeWaitMS += wait.Milliseconds()
	n.last = time.Now()
	st.ph.mu.Unlock()
}
