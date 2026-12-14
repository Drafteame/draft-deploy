package telemetry

import (
	"context"
	"encoding/binary"
	"strconv"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

var traceContext = propagation.TraceContext{}

// TraceID returns the trace id of the span in ctx, or "" when there is none
// (no provider, or sampled out). status prints it so an operation can be
// opened in Datadog from the command line.
func TraceID(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.TraceID().IsValid() {
		return ""
	}
	return sc.TraceID().String()
}

// TraceParent returns the W3C traceparent of the span in ctx, or "". It does
// not depend on the global propagator.
func TraceParent(ctx context.Context) string {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ""
	}
	carrier := propagation.MapCarrier{}
	traceContext.Inject(ctx, carrier)
	return carrier.Get("traceparent")
}

// LinkFromTraceParent turns a stored traceparent into a span link. ok is false
// for an empty or malformed value.
func LinkFromTraceParent(tp string) (trace.Link, bool) {
	if tp == "" {
		return trace.Link{}, false
	}
	ctx := traceContext.Extract(context.Background(), propagation.MapCarrier{"traceparent": tp})
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return trace.Link{}, false
	}
	return trace.Link{SpanContext: sc}, true
}

// LogFields returns key/value pairs for a structured log ("trace_id",
// "span_id", and Datadog's dd.trace_id and dd.span_id) so Datadog correlates logs with traces. It returns nil when there
// is no span, so it can always be appended:
//
//	logger.Info("step done", append(fields, telemetry.LogFields(ctx)...)...)
func LogFields(ctx context.Context) []any {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return nil
	}
	tid, sid := sc.TraceID(), sc.SpanID()
	return []any{
		"trace_id", tid.String(), "span_id", sid.String(),
		// Datadog's own log correlation keys: decimal, low 64 bits of the trace id.
		"dd.trace_id", strconv.FormatUint(binary.BigEndian.Uint64(tid[8:]), 10),
		"dd.span_id", strconv.FormatUint(binary.BigEndian.Uint64(sid[:]), 10),
	}
}
