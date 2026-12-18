package run

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func tracingConfig(mode string) map[string]model.ManifestField {
	cfg := baseConfig()
	if mode != "" {
		cfg["tracing"] = set(mode)
	}
	return cfg
}

func (e *env) tracingMode(t *testing.T) string { return e.tracingModeOf(t, "a") }

func (e *env) tracingModeOf(t *testing.T, key string) string {
	t.Helper()
	// The version the alias serves is what takes traffic.
	out, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(rService + "-" + rStage + "-" + key), Qualifier: aws.String("live")})
	if err != nil {
		t.Fatal(err)
	}
	if out.Configuration == nil || out.Configuration.TracingConfig == nil {
		return "<nil>"
	}
	return string(out.Configuration.TracingConfig.Mode)
}

func (e *env) deployTracing(t *testing.T, base *int64, code, mode, id string) {
	t.Helper()
	h := e.uploadPkg(base, pkgFn{key: "a", code: code, config: tracingConfig(mode)})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, id))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finish(nil)
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("deploy %s: status=%v err=%v", id, res.Status, err)
	}
}

// A deploy that sets tracing Active reaches the function, a later deploy with the same tracing keeps it, and a manifest that does not set tracing leaves the function as it is.
func TestDeployAppliesTracingAndLeavesItAloneWhenUnset(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	before := e.tracingMode(t)
	if before == "Active" {
		t.Fatalf("the function starts %s, the test needs it not Active", before)
	}

	e.deployTracing(t, i64(1), "code-a2", "Active", "x1")
	if got := e.tracingMode(t); got != "Active" {
		t.Fatalf("after deploy with tracing Active: %s", got)
	}

	// New code, same tracing.
	e.deployTracing(t, i64(2), "code-a3", "Active", "x2")
	if got := e.tracingMode(t); got != "Active" {
		t.Fatalf("after a code-only deploy: %s", got)
	}

	e.deployTracing(t, i64(3), "code-a4", "", "x3")
	if got := e.tracingMode(t); got != "Active" {
		t.Fatalf("a manifest without tracing changed it to %s", got)
	}

	e.deployTracing(t, i64(4), "code-a5", "PassThrough", "x4")
	if got := e.tracingMode(t); got != "PassThrough" {
		t.Fatalf("after deploy with tracing PassThrough: %s", got)
	}
}

// A function the deploy creates gets the tracing the manifest asks for.
func TestDeployCreatesAFunctionWithTheTracingOfTheManifest(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b", config: tracingConfig("Active")}, pkgFn{key: "c", code: "code-c"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finish(nil)
	if res, err := s.Execute(); err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("status=%v err=%v", res.Status, err)
	}
	if got := e.tracingModeOf(t, "b"); got != "Active" {
		t.Fatalf("b (tracing Active in the manifest) = %s", got)
	}
	if got := e.tracingModeOf(t, "c"); got == "Active" {
		t.Fatalf("c (no tracing in the manifest) = %s, want AWS's default", got)
	}
}
