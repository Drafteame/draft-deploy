package otel

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace/noop"
)

type otlpDoc struct {
	ResourceSpans []struct {
		ScopeSpans []struct {
			Spans []struct {
				Name         string `json:"name"`
				TraceID      string `json:"traceId"`
				SpanID       string `json:"spanId"`
				ParentSpanID string `json:"parentSpanId"`
				Status       struct {
					Code string `json:"code"`
				} `json:"status"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

func readSpans(t *testing.T, path string) map[string]struct{ trace, id, parent, status string } {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading spans: %v", err)
	}
	out := map[string]struct{ trace, id, parent, status string }{}
	for _, line := range splitLines(raw) {
		var doc otlpDoc
		if err := json.Unmarshal(line, &doc); err != nil {
			t.Fatalf("parsing %q: %v", line, err)
		}
		for _, rs := range doc.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					out[s.Name] = struct{ trace, id, parent, status string }{
						b64hex(t, s.TraceID), b64hex(t, s.SpanID), b64hex(t, s.ParentSpanID), s.Status.Code,
					}
				}
			}
		}
	}
	return out
}

func splitLines(b []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			if i > start {
				lines = append(lines, b[start:i])
			}
			start = i + 1
		}
	}
	if start < len(b) {
		lines = append(lines, b[start:])
	}
	return lines
}

func b64hex(t *testing.T, s string) string {
	t.Helper()
	if s == "" {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("decoding %q: %v", s, err)
	}
	return hex.EncodeToString(raw)
}

func resetGlobals(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })
}

func TestInitDisabledIsNoop(t *testing.T) {
	resetGlobals(t)
	t.Setenv(EnabledEnv, "")
	ctx, shutdown := Init(context.Background(), "test")
	ctx, span := Tracer().Start(ctx, "noop")
	if span.SpanContext().IsValid() {
		t.Fatalf("expected a no-op span when tracing is disabled")
	}
	End(span, nil)
	if got := Inject(ctx); len(got) != 0 {
		t.Fatalf("expected no propagation env, got %v", got)
	}
	shutdown(context.Background())
}

func TestInitFileExporterNestsUnderTraceparent(t *testing.T) {
	resetGlobals(t)
	out := filepath.Join(t.TempDir(), "nested", "spans.json")
	t.Setenv(EnabledEnv, "true")
	t.Setenv(FileEnv, out)
	t.Setenv(ExporterEnv, "")
	t.Setenv(TraceParentEnv, "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	t.Setenv("GITHUB_RUN_ID", "42")

	ctx, shutdown := Init(context.Background(), "test")

	var err error
	ctx, root := Tracer().Start(ctx, "root")
	_, child := Tracer().Start(ctx, "child")
	env := Inject(ctx)
	err = errors.New("boom")
	End(child, err)
	End(root, nil)
	shutdown(context.Background())

	spans := readSpans(t, out)
	if len(spans) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(spans))
	}
	if spans["root"].trace != "0af7651916cd43dd8448eb211c80319c" {
		t.Fatalf("root trace id = %s, want inbound trace", spans["root"].trace)
	}
	if spans["root"].parent != "b7ad6b7169203331" {
		t.Fatalf("root parent = %s, want inbound span", spans["root"].parent)
	}
	if spans["child"].parent != spans["root"].id {
		t.Fatalf("child parent = %s, want root %s", spans["child"].parent, spans["root"].id)
	}
	if spans["child"].status != "STATUS_CODE_ERROR" || spans["root"].status != "STATUS_CODE_OK" {
		t.Fatalf("unexpected statuses: child=%s root=%s", spans["child"].status, spans["root"].status)
	}
	if env[TraceParentEnv] != "00-0af7651916cd43dd8448eb211c80319c-"+spans["root"].id+"-01" {
		t.Fatalf("Inject = %v, want traceparent of root", env)
	}
}

func TestInitBadExporterStaysOff(t *testing.T) {
	resetGlobals(t)
	t.Setenv(EnabledEnv, "true")
	t.Setenv(ExporterEnv, "bogus")
	ctx, shutdown := Init(context.Background(), "test")
	_, span := Tracer().Start(ctx, "x")
	if span.SpanContext().IsValid() {
		t.Fatalf("expected tracing to stay off on a bad exporter")
	}
	shutdown(context.Background())
}
