package otel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

// fileClient is an otlptrace.Client that appends each export batch to a file
// as one OTLP/JSON line. It reuses the OTLP exporter's own protobuf
// transformation, so the output is exactly what an OTLP/HTTP+JSON receiver
// would get. Note protojson renders bytes fields (trace/span IDs) as base64,
// unlike the Collector's fileexporter which uses hex; consumers accept both.
type fileClient struct {
	path string
	mu   sync.Mutex
}

var _ otlptrace.Client = (*fileClient)(nil)

func newFileClient(path string) *fileClient {
	return &fileClient{path: path}
}

func (c *fileClient) Start(context.Context) error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return fmt.Errorf("creating span file directory: %w", err)
	}
	return nil
}

func (c *fileClient) Stop(context.Context) error { return nil }

func (c *fileClient) UploadTraces(_ context.Context, spans []*tracepb.ResourceSpans) error {
	if len(spans) == 0 {
		return nil
	}
	payload, err := protojson.MarshalOptions{Multiline: false}.Marshal(&coltracepb.ExportTraceServiceRequest{ResourceSpans: spans})
	if err != nil {
		return fmt.Errorf("encoding spans: %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	f, err := os.OpenFile(c.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("opening span file: %w", err)
	}
	defer f.Close()

	if _, err := f.Write(append(payload, '\n')); err != nil {
		return fmt.Errorf("writing span file: %w", err)
	}
	return nil
}
