// Package telemetry is the tracing contract of the recoverable deploy mode: the
// fixed names of spans, events and attributes, and the helpers that emit them.
// Span names and attribute keys are a public API (dashboards and queries depend
// on them), so they are closed sets: variable data always goes in attributes,
// never in a name, and there is no generic "set attributes from a map" call.
//
// # Rules
//
//   - Only the global OpenTelemetry API is used; this package never installs a
//     provider or exporter (draft-deploy PR #23 does). Without a provider every
//     helper is a no-op and a deploy behaves exactly as before.
//   - Telemetry never changes a result: helpers return no error and never panic.
//   - The tracer comes from the provider of the span in the context, falling
//     back to the global one. A test gives its context a span of its own
//     provider (telemetrytest.NewRecorder) and runs in parallel without sharing
//     global state.
//   - Never put in an attribute: environment variable values, SSM values,
//     secrets, payloads, bodies of Lambda responses, or AWS error text. The
//     only place for an error text is error.message, written by SetError.
//   - Errors use SetError (status, error.message, error.type, error.stack,
//     error.class), never span.RecordError. Log an error once, at the edge,
//     with LogFields(ctx) so the log joins the trace.
//
// # Detail
//
// By default a run exports the phase model (phases.go): deploy, deploy.preflight,
// deploy.package, deploy.prepare, deploy.publish, one deploy.function per function, deploy.traffic_swap and
// deploy.finalize. The helpers below keep the same signatures, but a step, a
// ledger write, an observation or a validation is then folded into the span of
// its phase (attributes, counters and events) instead of being a span. With
// DRAFT_DEPLOY_OTEL_DETAIL=full (debug only, never set in CI) every one of them
// is a span, and so is every AWS call. The calls are counted into the span that owns them in both
// (aws.calls, aws.retries, aws.throttles).
//
// # Instrumenting a step in five lines
//
//	ctx, end := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: s.Seq, Kind: s.Kind, Function: fn})
//	defer end(nil)                      // safe after end(err); also marks a panic
//	pctx, endIntent := telemetry.Phase(ctx, telemetry.PhaseIntent)
//	endIntent(err)                      // end(err) at the single place that returns
//	telemetry.Annotate(ctx, telemetry.StepResult{Status: model.StepConfirmed, Attempts: n})
//
// Prefer a named return and `defer telemetry.EndWith(end, &err)()`: the span ends
// with the error the function returns. Mind the final (): `defer
// telemetry.EndWith(end, &err)` compiles but never ends the span; a repository
// test rejects it.
//
// # Attribute or event
//
// An attribute is one value of a span (a total, a final state); an event is one
// occurrence at an instant inside a span (each retry, a lost lease). Aggregates
// go in attributes (step.retry.count) so they can be queried and grouped;
// occurrences also go as events so each one is visible on the timeline.
//
// The span tree, the attributes and who emits each span are in
// docs/recovery/CONTRACTS.md, section "Telemetry".
package telemetry
