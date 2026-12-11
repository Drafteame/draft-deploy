// Package telemetrytest records the spans of a test in memory and asserts on
// their tree, attributes, events and errors.
//
// NewRecorder gives each test its own TracerProvider and a context with a root
// span: every helper of package telemetry that starts from that context records
// into that recorder only (see telemetry.tracerFor), so tests run with
// t.Parallel() without sharing the global provider.
//
//	rec, ctx := telemetrytest.NewRecorder(t)
//	ctx, end := telemetry.StartRun(ctx, info, "")
//	... code under test, called with ctx ...
//	end(nil)
//	step := rec.One(t, telemetry.SpanStep)
//	step.RequireAttr(t, "step.kind", "UPDATE_CODE")
//
// Only ended spans are visible; the recorder fails the test at cleanup if a
// span of the test was started and never ended (it would not be exported).
package telemetrytest

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

const rootName = "test.root"

// Recorder holds the spans of one test.
type Recorder struct {
	sr   *tracetest.SpanRecorder
	tp   *sdktrace.TracerProvider
	root trace.Span
}

// Event is a span event.
type Event struct {
	Time  time.Time
	Name  string
	Attrs map[string]attribute.Value
}

// Span is a read-only copy of a recorded span.
type Span struct {
	Name              string
	SpanID, ParentID  string
	TraceID           string
	Attrs             map[string]attribute.Value
	Events            []Event
	StatusCode        codes.Code
	StatusDescription string
	Links             []trace.Link
	Start, End        time.Time
	rootParent        bool
}

// NewRecorder returns a recorder with its own provider and a context holding
// the test root span. It ends the provider at cleanup.
//
// The run is recorded in the full detail (every step, phase and observation is
// its own span), which is what the unit tests of each component assert on.
// NewPhasesRecorder records what a deploy exports by default.
func NewRecorder(t testing.TB) (*Recorder, context.Context) {
	t.Helper()
	d := telemetry.DetailFull
	return newRecorder(t, &d)
}

// NewPhasesRecorder is NewRecorder for the default detail: the phase model
// (deploy, prepare, publish, one span per function, rollout, finalize).
func NewPhasesRecorder(t testing.TB) (*Recorder, context.Context) {
	t.Helper()
	d := telemetry.DetailPhases
	return newRecorder(t, &d)
}

// NewEnvRecorder is NewRecorder without forcing the detail: DRAFT_DEPLOY_OTEL_DETAIL
// decides, as in production.
func NewEnvRecorder(t testing.TB) (*Recorder, context.Context) {
	t.Helper()
	return newRecorder(t, nil)
}

func newRecorder(t testing.TB, d *telemetry.Detail) (*Recorder, context.Context) {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	base := t.Context()
	if d != nil {
		base = telemetry.WithDetail(base, *d)
	}
	ctx, root := tp.Tracer("telemetrytest").Start(base, rootName)
	rec := &Recorder{sr: sr, tp: tp, root: root}
	t.Cleanup(func() {
		root.End()
		_ = tp.Shutdown(context.Background())
		if started, ended := len(sr.Started()), len(sr.Ended()); started != ended {
			t.Errorf("telemetrytest: %d span(s) started but never ended: %s", started-ended, strings.Join(rec.unended(), ", "))
		}
	})
	return rec, ctx
}

func (r *Recorder) unended() []string {
	done := map[string]bool{}
	for _, s := range r.sr.Ended() {
		done[s.SpanContext().SpanID().String()] = true
	}
	var out []string
	for _, s := range r.sr.Started() {
		if !done[s.SpanContext().SpanID().String()] {
			out = append(out, s.Name())
		}
	}
	return out
}

func convert(s sdktrace.ReadOnlySpan, rootID string) Span {
	out := Span{
		Name: s.Name(), SpanID: s.SpanContext().SpanID().String(), TraceID: s.SpanContext().TraceID().String(),
		ParentID: s.Parent().SpanID().String(), StatusCode: s.Status().Code, StatusDescription: s.Status().Description,
		Attrs: map[string]attribute.Value{}, Start: s.StartTime(), End: s.EndTime(),
	}
	for _, l := range s.Links() {
		out.Links = append(out.Links, trace.Link{SpanContext: l.SpanContext, Attributes: l.Attributes})
	}
	out.rootParent = out.ParentID == rootID
	for _, kv := range s.Attributes() {
		out.Attrs[string(kv.Key)] = kv.Value
	}
	for _, e := range s.Events() {
		ev := Event{Time: e.Time, Name: e.Name, Attrs: map[string]attribute.Value{}}
		for _, kv := range e.Attributes {
			ev.Attrs[string(kv.Key)] = kv.Value
		}
		out.Events = append(out.Events, ev)
	}
	return out
}

// Spans returns the ended spans, in the order they ended, without the test root.
func (r *Recorder) Spans() []Span {
	rootID := r.root.SpanContext().SpanID().String()
	var out []Span
	for _, s := range r.sr.Ended() {
		if s.Name() == rootName {
			continue
		}
		out = append(out, convert(s, rootID))
	}
	return out
}

// Named returns the ended spans with the given name.
func (r *Recorder) Named(name telemetry.SpanName) []Span {
	var out []Span
	for _, s := range r.Spans() {
		if s.Name == name.String() {
			out = append(out, s)
		}
	}
	return out
}

// One returns the only span with that name and fails the test otherwise.
func (r *Recorder) One(t testing.TB, name telemetry.SpanName) Span {
	t.Helper()
	got := r.Named(name)
	if len(got) != 1 {
		t.Fatalf("want exactly one %q span, got %d", name, len(got))
	}
	return got[0]
}

// Children returns the ended spans whose parent is s.
func (r *Recorder) Children(s Span) []Span {
	var out []Span
	for _, c := range r.Spans() {
		if c.ParentID == s.SpanID {
			out = append(out, c)
		}
	}
	return out
}

// Tree renders the span tree as indented names, children in start-independent
// sorted order (by name, then by step.seq), each followed by the requested
// attributes (those present). It has no times or ids, so it is stable and fit
// for golden comparisons.
func (r *Recorder) Tree(attrKeys ...attribute.Key) string {
	spans := r.Spans()
	var lines []string
	var walk func(parent string, depth int)
	walk = func(parent string, depth int) {
		var kids []Span
		for _, s := range spans {
			if s.ParentID == parent {
				kids = append(kids, s)
			}
		}
		sort.SliceStable(kids, func(i, j int) bool {
			if kids[i].Name != kids[j].Name {
				return kids[i].Name < kids[j].Name
			}
			return kids[i].Attrs["step.seq"].AsInt64() < kids[j].Attrs["step.seq"].AsInt64()
		})
		for _, k := range kids {
			line := strings.Repeat("  ", depth) + k.Name
			for _, key := range attrKeys {
				if v, ok := k.Attrs[string(key)]; ok {
					line += fmt.Sprintf(" %s=%s", key, v.Emit())
				}
			}
			lines = append(lines, line)
			walk(k.SpanID, depth+1)
		}
	}
	walk(r.root.SpanContext().SpanID().String(), 0)
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// Attr returns an attribute value.
func (s Span) Attr(key string) (attribute.Value, bool) {
	v, ok := s.Attrs[key]
	return v, ok
}

// String returns a string attribute, "" when missing.
func (s Span) String(key string) string { return s.Attrs[key].AsString() }

// RequireAttr fails the test unless the attribute equals want (string, int,
// int64, bool or float64).
func (s Span) RequireAttr(t testing.TB, key string, want any) {
	t.Helper()
	v, ok := s.Attrs[key]
	if !ok {
		t.Fatalf("span %q has no attribute %q (has %v)", s.Name, key, s.keys())
	}
	var got any
	switch v.Type() {
	case attribute.STRING:
		got = v.AsString()
	case attribute.INT64:
		got = v.AsInt64()
		if i, isInt := want.(int); isInt {
			want = int64(i)
		}
	case attribute.BOOL:
		got = v.AsBool()
	case attribute.FLOAT64:
		got = v.AsFloat64()
	case attribute.STRINGSLICE:
		got = strings.Join(v.AsStringSlice(), ",")
	default:
		got = v.Emit()
	}
	if got != want {
		t.Fatalf("span %q attribute %q = %v (%T), want %v (%T)", s.Name, key, got, got, want, want)
	}
}

// RequireNoAttr fails the test if the attribute is present.
func (s Span) RequireNoAttr(t testing.TB, key string) {
	t.Helper()
	if _, ok := s.Attrs[key]; ok {
		t.Fatalf("span %q must not have attribute %q", s.Name, key)
	}
}

// RequireError fails unless the span carries the Datadog error convention
// (status Error, error.message, error.type, error.stack) and the given class.
func (s Span) RequireError(t testing.TB, class string) {
	t.Helper()
	if s.StatusCode != codes.Error {
		t.Fatalf("span %q status = %v, want Error", s.Name, s.StatusCode)
	}
	for _, k := range []string{"error.message", "error.type", "error.stack"} {
		if s.String(k) == "" {
			t.Fatalf("span %q has no %s", s.Name, k)
		}
	}
	s.RequireAttr(t, "error.class", class)
	for _, e := range s.Events {
		if e.Name == "exception" {
			t.Fatalf("span %q has an exception event: RecordError must not be used", s.Name)
		}
	}
}

// EventsNamed returns the events with that name.
func (s Span) EventsNamed(name telemetry.EventName) []Event {
	var out []Event
	for _, e := range s.Events {
		if e.Name == name.String() {
			out = append(out, e)
		}
	}
	return out
}

func (s Span) keys() []string {
	var ks []string
	for k := range s.Attrs {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// FindValue returns where each forbidden value appears (span name, attribute
// key or value, event, status description, link attributes), empty if nowhere.
// Empty forbidden values are ignored. The check is a substring match.
func FindValue(r *Recorder, forbidden ...string) []string {
	var hits []string
	check := func(where, text string) {
		for _, f := range forbidden {
			if f != "" && strings.Contains(text, f) {
				hits = append(hits, fmt.Sprintf("%s contains %q", where, f))
			}
		}
	}
	attrs := func(where string, m map[string]attribute.Value) {
		for k, v := range m {
			check(where+" attribute key "+k, k)
			check(where+" attribute "+k, v.Emit()) // JSON-escaped for lists
			// The raw values too: Emit escapes quotes, backslashes and newlines.
			switch v.Type() {
			case attribute.STRING:
				check(where+" attribute "+k, v.AsString())
			case attribute.STRINGSLICE:
				for _, item := range v.AsStringSlice() {
					check(where+" attribute "+k, item)
				}
			}
		}
	}
	for _, s := range r.Spans() {
		check("span name "+s.Name, s.Name)
		check("span "+s.Name+" status", s.StatusDescription)
		attrs("span "+s.Name, s.Attrs)
		for _, e := range s.Events {
			check("span "+s.Name+" event name "+e.Name, e.Name)
			attrs("span "+s.Name+" event "+e.Name, e.Attrs)
		}
		for _, l := range s.Links {
			for _, kv := range l.Attributes {
				attrs("span "+s.Name+" link", map[string]attribute.Value{string(kv.Key): kv.Value})
			}
		}
	}
	return hits
}

// AssertNoValue fails the test if any forbidden value (a sentinel secret put in
// the environment, SSM or a payload) appears anywhere in the recorded spans:
// names, attributes, events, status and error messages.
func AssertNoValue(t testing.TB, r *Recorder, forbidden ...string) {
	t.Helper()
	for _, h := range FindValue(r, forbidden...) {
		t.Errorf("forbidden value leaked into telemetry: %s", h)
	}
}
