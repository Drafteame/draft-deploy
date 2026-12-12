package deploy

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The deploy span of a recoverable run starts with the command: the preflight and the package are phases of it, with their own times,
// even though the run only opens its span once the package is ready.
func TestDeploySpanCoversPreflightAndPackage(t *testing.T) { // not parallel: it installs the global provider
	sr := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)))
	t.Cleanup(func() { otel.SetTracerProvider(trace.NewNoopTracerProvider()) })

	var c seamCounting
	env := map[string]string{"GITHUB_RUN_ID": "1", "GITHUB_RUN_ATTEMPT": "1", "GITHUB_SHA": testGitSHA}
	runSeam(t, func(d *Deps) {
		d.Recovery = &Recovery{
			Flags:      recovery.Config{StateTable: "state", PackageBucket: "bucket", RequestID: "req-early"},
			Getenv:     func(k string) string { return env[k] },
			NewFactory: c.newFactory,
			Package: func(context.Context, Options, PackageRequest) (string, error) {
				time.Sleep(20 * time.Millisecond)
				return "hash-1", nil
			},
			Deploy: func(ctx context.Context, _ runpkg.Deps, in runpkg.Input) (runpkg.Report, error) {
				_, end := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy, Service: in.Service}, "")
				end(nil)
				return runpkg.Report{Result: "SUCCEEDED", ExitCode: runpkg.ExitOK}, nil
			},
		}
	})

	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range sr.Ended() {
		byName[s.Name()] = s
	}
	run, pre, pkg := byName[telemetry.SpanRun.String()], byName[telemetry.SpanPreflight.String()], byName[telemetry.SpanPackage.String()]
	if run == nil || pre == nil || pkg == nil {
		t.Fatalf("spans: deploy=%v preflight=%v package=%v (all of %d)", run != nil, pre != nil, pkg != nil, len(byName))
	}
	for _, s := range []sdktrace.ReadOnlySpan{pre, pkg} {
		if s.Parent().SpanID() != run.SpanContext().SpanID() {
			t.Errorf("%s is not a child of deploy", s.Name())
		}
		if s.StartTime().Before(run.StartTime()) || s.EndTime().After(run.EndTime()) {
			t.Errorf("%s (%s..%s) is outside deploy (%s..%s)", s.Name(), s.StartTime(), s.EndTime(), run.StartTime(), run.EndTime())
		}
	}
	if !pre.EndTime().Before(pkg.StartTime()) && !pre.EndTime().Equal(pkg.StartTime()) {
		t.Errorf("preflight ends at %s, after the package starts at %s", pre.EndTime(), pkg.StartTime())
	}
	if d := pkg.EndTime().Sub(pkg.StartTime()); d < 20*time.Millisecond {
		t.Errorf("package lasts %s, want at least the 20ms of its work", d)
	}
	// The command's own span starts before everything the run exports: deploy is not later than it.
	if cmd := byName["draft-deploy deploy"]; cmd != nil && run.StartTime().Before(cmd.StartTime()) {
		t.Errorf("deploy starts at %s, before the command at %s", run.StartTime(), cmd.StartTime())
	}
}
