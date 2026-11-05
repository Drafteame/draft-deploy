// Package otel bootstraps OpenTelemetry tracing for the CLI.
//
// Tracing is opt-in (DRAFT_DEPLOY_OTEL_ENABLED=true) and can never change the
// outcome of a deploy: when disabled the global provider stays the no-op one,
// and every failure inside this package is logged as a warning and swallowed.
//
// Exporters, chosen with DRAFT_DEPLOY_OTEL_EXPORTER:
//
//   - file: append OTLP/JSON ExportTraceServiceRequest documents (one per
//     export batch, one per line) to DRAFT_DEPLOY_OTEL_FILE. No Collector
//     needed. This is the input of backend-ci's `otel-to-ci-spans`, which
//     replays the tree as Datadog CI Visibility custom spans. Default when
//     DRAFT_DEPLOY_OTEL_FILE is set.
//   - otlp: OTLP/HTTP protobuf, configured by the standard
//     OTEL_EXPORTER_OTLP_* variables (same contract as Drafteame/api). Points
//     at a local Collector, Jaeger, or Datadog's agentless intake. Default
//     otherwise.
//   - none: provider without exporter (spans are built and dropped).
//
// Context propagation uses the W3C TRACEPARENT / TRACESTATE environment
// variables: Init makes the root span a child of an inbound TRACEPARENT (the
// backend-ci deploy runner exports one per command), so draft-deploy nests
// under the command that launched it instead of starting its own trace.
package otel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

const (
	// EnabledEnv turns tracing on when set to true/1/yes.
	EnabledEnv = "DRAFT_DEPLOY_OTEL_ENABLED"
	// ExporterEnv selects the exporter: file, otlp or none.
	ExporterEnv = "DRAFT_DEPLOY_OTEL_EXPORTER"
	// FileEnv is the OTLP/JSON output path of the file exporter.
	FileEnv = "DRAFT_DEPLOY_OTEL_FILE"
	// TraceParentEnv carries the inbound W3C trace context.
	TraceParentEnv = "TRACEPARENT"
	// TraceStateEnv carries the inbound W3C trace state.
	TraceStateEnv = "TRACESTATE"

	serviceName     = "draft-deploy"
	tracerName      = "github.com/Drafteame/draft-deploy"
	shutdownTimeout = 10 * time.Second
)

// githubResourceAttrs maps GitHub Actions variables to resource attributes,
// the same keys the deploy runner and the OTel githubreceiver use, so a span
// can always be matched to its workflow run and job.
var githubResourceAttrs = map[string]string{
	"GITHUB_REPOSITORY":  "vcs.repository.name",
	"GITHUB_SHA":         "vcs.ref.head.revision",
	"GITHUB_REF_NAME":    "vcs.ref.head.name",
	"GITHUB_WORKFLOW":    "cicd.pipeline.name",
	"GITHUB_RUN_ID":      "cicd.pipeline.run.id",
	"GITHUB_RUN_ATTEMPT": "cicd.pipeline.run.attempt",
	"GITHUB_JOB":         "cicd.pipeline.task.name",
	"JOB_CHECK_RUN_ID":   "cicd.pipeline.task.run.id",
	"GITHUB_ACTOR":       "cicd.pipeline.run.actor",
	"RUNNER_NAME":        "cicd.worker.name",
}

// Shutdown flushes and stops the provider. Safe to call when tracing is off.
type Shutdown func(context.Context)

// Enabled reports whether tracing was requested through the environment.
func Enabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnabledEnv))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// Tracer returns the CLI tracer from the global provider (no-op unless Init
// installed a real one).
func Tracer() trace.Tracer {
	return otel.Tracer(tracerName)
}

// Init installs the global tracer provider when tracing is enabled and
// returns a context carrying the inbound TRACEPARENT, if any. It never
// fails: on any error tracing stays off and a warning is logged.
func Init(ctx context.Context, version string) (context.Context, Shutdown) {
	noop := func(context.Context) {}
	if !Enabled() {
		return ctx, noop
	}

	tp, err := newProvider(ctx, version)
	if err != nil {
		log.Warnf("otel: tracing disabled: %v", err)
		return ctx, noop
	}

	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		log.Warnf("otel: %v", err)
	}))

	ctx = extractParent(ctx)

	return ctx, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, shutdownTimeout)
		defer cancel()
		if err := tp.ForceFlush(ctx); err != nil {
			log.Warnf("otel: flush failed: %v", err)
		}
		if err := tp.Shutdown(ctx); err != nil {
			log.Warnf("otel: shutdown failed: %v", err)
		}
	}
}

func newProvider(ctx context.Context, version string) (*sdktrace.TracerProvider, error) {
	attrs := []attribute.KeyValue{
		semconv.ServiceName(serviceName),
		semconv.ServiceVersion(version),
	}
	if stage := os.Getenv("STAGE"); stage != "" {
		attrs = append(attrs, attribute.String("deployment.environment.name", stage))
	}
	for env, key := range githubResourceAttrs {
		if v := os.Getenv(env); v != "" {
			attrs = append(attrs, attribute.String(key, v))
		}
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(attrs...),
		resource.WithFromEnv(), // OTEL_RESOURCE_ATTRIBUTES / OTEL_SERVICE_NAME
	)
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		return nil, fmt.Errorf("building resource: %w", err)
	}

	exporter, err := newExporter(ctx)
	if err != nil {
		return nil, err
	}

	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())),
	}
	if exporter != nil {
		opts = append(opts, sdktrace.WithBatcher(exporter, sdktrace.WithBatchTimeout(time.Second)))
	}

	return sdktrace.NewTracerProvider(opts...), nil
}

func newExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	kind := strings.ToLower(strings.TrimSpace(os.Getenv(ExporterEnv)))
	if kind == "" {
		if os.Getenv(FileEnv) != "" {
			kind = "file"
		} else {
			kind = "otlp"
		}
	}

	switch kind {
	case "file":
		path := os.Getenv(FileEnv)
		if path == "" {
			return nil, fmt.Errorf("%s=file requires %s", ExporterEnv, FileEnv)
		}
		return otlptrace.New(ctx, newFileClient(path))
	case "otlp":
		// Endpoint, headers, timeout and TLS come from OTEL_EXPORTER_OTLP_*.
		return otlptracehttp.New(ctx)
	case "none":
		return nil, nil
	default:
		return nil, fmt.Errorf("unknown %s=%q (file, otlp, none)", ExporterEnv, kind)
	}
}

// extractParent reads TRACEPARENT / TRACESTATE from the environment into ctx.
func extractParent(ctx context.Context) context.Context {
	traceparent := os.Getenv(TraceParentEnv)
	if traceparent == "" {
		return ctx
	}
	carrier := propagation.MapCarrier{"traceparent": traceparent}
	if ts := os.Getenv(TraceStateEnv); ts != "" {
		carrier["tracestate"] = ts
	}
	return otel.GetTextMapPropagator().Extract(ctx, carrier)
}

// Inject returns env entries (KEY=VALUE) carrying the span in ctx, for child
// processes that understand TRACEPARENT.
func Inject(ctx context.Context) map[string]string {
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	out := map[string]string{}
	if v, ok := carrier["traceparent"]; ok {
		out[TraceParentEnv] = v
	}
	if v, ok := carrier["tracestate"]; ok {
		out[TraceStateEnv] = v
	}
	return out
}

// End closes span, marking it as an error when err is not nil. Use with
// defer and a named error return:
//
//	ctx, span := otel.Tracer().Start(ctx, "build")
//	defer func() { otel.End(span, err) }()
func End(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	} else {
		span.SetStatus(codes.Ok, "")
	}
	span.End()
}
