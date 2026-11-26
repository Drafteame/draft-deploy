// The global-provider fallback needs a process-wide provider, so it lives in its
// own test binary: the telemetry package tests rely on the global one being a no-op.
package globaltest

import (
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Production: no recording span in the context, the global provider records.
// A remote parent (valid span context, no-op provider, as extracted from
// TRACEPARENT) must NOT silence the global provider.
func TestFallsBackToTheGlobalProvider(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(trace.NewNoopTracerProvider()) })

	_, end := telemetry.Start(t.Context(), telemetry.SpanPlan)
	end(nil)

	tid, _ := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	sid, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	remote := trace.ContextWithRemoteSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, Remote: true}))
	_, endRun := telemetry.StartRun(remote, telemetry.RunInfo{Service: "svc"}, "")
	endRun(nil)

	ended := sr.Ended()
	if len(ended) != 2 {
		t.Fatalf("global provider recorded %d spans, want 2", len(ended))
	}
	if got := ended[1].Parent().TraceID(); got != tid {
		t.Fatalf("recovery.run must be a child of the remote parent, trace %s", got)
	}
}
