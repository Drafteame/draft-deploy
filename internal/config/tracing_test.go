package config

import "testing"

func tracingService(t *testing.T, serviceTracing, fnTracing string) (*ServiceConfig, error) {
	t.Helper()
	svc := `{"stage":"dev","name":"svc","alias":"live","role":"r","functions":{"api":{},"worker":{"tracing":"` + fnTracing + `"}}`
	if serviceTracing != "" {
		svc += `,"tracing":"` + serviceTracing + `"`
	}
	return Parse([]byte(svc + `}`))
}

func TestTracingIsUnmanagedWhenTheServiceDoesNotSetIt(t *testing.T) {
	svc, err := tracingService(t, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"api", "worker"} {
		fn, err := svc.ResolveFunction(key)
		if err != nil {
			t.Fatal(err)
		}
		if fn.Tracing != "" {
			t.Fatalf("%s: tracing = %q, want empty (not managed)", key, fn.Tracing)
		}
	}
}

func TestTracingOfTheServiceAppliesToEveryFunctionAndTheFunctionOverridesIt(t *testing.T) {
	svc, err := tracingService(t, "Active", "PassThrough")
	if err != nil {
		t.Fatal(err)
	}
	api, _ := svc.ResolveFunction("api")
	worker, _ := svc.ResolveFunction("worker")
	if api.Tracing != "Active" || worker.Tracing != "PassThrough" {
		t.Fatalf("api = %q, worker = %q, want Active and PassThrough", api.Tracing, worker.Tracing)
	}
}

func TestTracingRejectsAnythingButActiveAndPassThrough(t *testing.T) {
	if _, err := tracingService(t, "Enabled", ""); err == nil {
		t.Fatal("service tracing Enabled was accepted")
	}
	if _, err := tracingService(t, "", "active"); err == nil {
		t.Fatal("function tracing active (lowercase) was accepted")
	}
}
