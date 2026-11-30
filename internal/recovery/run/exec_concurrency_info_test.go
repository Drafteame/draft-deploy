package run

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// preparedConfig is the function config exactly as internal/actions/prepare
// manifestConfig writes it: concurrency and provisionedConcurrency are `remove`
// when the service configuration does not declare them and `set` when it does.
// (run cannot import prepare: prepare depends on run. prepare's own test,
// TestManifest..., pins the remove/set behavior of that function.)
func preparedConfig(reserved, provisioned *int) map[string]model.ManifestField {
	cfg := baseConfig()
	cfg["concurrency"] = model.ManifestField{Action: model.FieldRemove}
	cfg["provisionedConcurrency"] = model.ManifestField{Action: model.FieldRemove}
	if reserved != nil {
		cfg["concurrency"] = set(*reserved)
	}
	if provisioned != nil {
		cfg["provisionedConcurrency"] = set(*provisioned)
	}
	return cfg
}

func intp(v int) *int { return &v }

// deploy1 closes generation 2 with the given config; then "autoscaling" puts
// provisioned=20 on the alias and reserved=7 on the function.
func concurrencyScenario(t *testing.T, cfg1, cfg2 map[string]model.ManifestField, pre func(e *env)) (*env, Report) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h1 := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg1})
	in1 := e.execInput(h1, "x1")
	in1.RequestID = "req-1"
	if rep, err := Deploy(t.Context(), e.execDeps(), in1); err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy 1: %v %+v", err, rep)
	}
	pre(e)
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3", config: cfg2})
	in2 := e.execInput(h2, "x2")
	in2.RequestID = "req-2"
	rep, err := Deploy(t.Context(), e.execDeps(), in2)
	if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy 2: %v %+v, want SUCCEEDED (not blocked as drift)", err, rep)
	}
	return e, rep
}

func (e *env) externalConcurrency(t *testing.T) {
	t.Helper()
	if _, err := e.lam.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
		FunctionName: ptr(e.names["a"]), Qualifier: ptr("live"), ProvisionedConcurrentExecutions: ptr(int32(20))}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: ptr(e.names["a"]), ReservedConcurrentExecutions: ptr(int32(7))}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) finalConcurrency(t *testing.T) (reserved, provisioned *int32) {
	t.Helper()
	fn, err := e.lam.GetFunctionConcurrency(t.Context(), &lambda.GetFunctionConcurrencyInput{FunctionName: ptr(e.names["a"])})
	if err != nil {
		t.Fatal(err)
	}
	reserved = fn.ReservedConcurrentExecutions
	if pc, err := e.lam.GetProvisionedConcurrencyConfig(t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: ptr(e.names["a"]), Qualifier: ptr("live")}); err == nil {
		provisioned = pc.RequestedProvisionedConcurrentExecutions
	}
	return reserved, provisioned
}

func wantWarning(t *testing.T, rep Report, parts ...string) {
	t.Helper()
	for _, w := range rep.Warnings {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(w, p)
		}
		if ok {
			return
		}
	}
	t.Fatalf("no warning with %q in %q", parts, rep.Warnings)
}

func noWarning(t *testing.T, rep Report, part string) {
	t.Helper()
	for _, w := range rep.Warnings {
		if strings.Contains(w, part) {
			t.Fatalf("unexpected warning %q", w)
		}
	}
}

// Undeclared + an external value in AWS: not drift, the deploy proceeds and
// REMOVES the value (same as the non-recoverable deploy), with an explicit warning.
func TestUndeclaredConcurrencyIsRemovedWithAWarning(t *testing.T) {
	cfg := preparedConfig(nil, nil)
	e, rep := concurrencyScenario(t, cfg, preparedConfig(nil, nil), func(e *env) { e.externalConcurrency(t) })
	wantWarning(t, rep, "warning: ", "provisionedConcurrency of a is 20 in AWS and was (unset)", "will be removed because the service configuration does not declare it (same as the non-recoverable deploy)")
	wantWarning(t, rep, "warning: ", "reservedConcurrency of a is 7 in AWS and was (unset)", "will be removed because the service configuration does not declare it (same as the non-recoverable deploy)")
	noWarning(t, rep, "info: ")
	if n := e.lam.CallCount("DeleteProvisionedConcurrencyConfig"); n != 1 {
		t.Fatalf("DeleteProvisionedConcurrencyConfig calls = %d, want 1", n)
	}
	if n := e.lam.CallCount("DeleteFunctionConcurrency"); n != 1 {
		t.Fatalf("DeleteFunctionConcurrency calls = %d, want 1", n)
	}
	if r, p := e.finalConcurrency(t); r != nil || p != nil {
		t.Fatalf("final reserved=%v provisioned=%v, want both removed", aws.ToInt32(r), aws.ToInt32(p))
	}
}

// Declared with a value other than the observed one: the declared value is applied.
func TestDeclaredConcurrencyOverridesTheObservedOne(t *testing.T) {
	e, rep := concurrencyScenario(t, preparedConfig(nil, nil), preparedConfig(intp(9), intp(5)), func(e *env) { e.externalConcurrency(t) })
	wantWarning(t, rep, "warning: ", "provisionedConcurrency of a is 20 in AWS and was (unset)", "it will be set to 5")
	wantWarning(t, rep, "warning: ", "reservedConcurrency of a is 7 in AWS and was (unset)", "it will be set to 9")
	if n := e.lam.CallCount("PutProvisionedConcurrencyConfig"); n != 2 { // the test's own put + the deploy's
		t.Fatalf("PutProvisionedConcurrencyConfig calls = %d, want 2", n)
	}
	if n := e.lam.CallCount("PutFunctionConcurrency"); n != 2 {
		t.Fatalf("PutFunctionConcurrency calls = %d, want 2", n)
	}
	if r, p := e.finalConcurrency(t); aws.ToInt32(r) != 9 || aws.ToInt32(p) != 5 {
		t.Fatalf("final reserved=%v provisioned=%v, want 9 and 5", aws.ToInt32(r), aws.ToInt32(p))
	}
}

// Declared equal to the observed value: the plan makes no call on the field and
// the line, if any, is info and never says "removed" or "set".
func TestDeclaredConcurrencyEqualToObservedMakesNoCall(t *testing.T) {
	e, rep := concurrencyScenario(t, preparedConfig(nil, nil), preparedConfig(intp(7), intp(20)), func(e *env) { e.externalConcurrency(t) })
	noWarning(t, rep, "will be")
	if n := e.lam.CallCount("PutProvisionedConcurrencyConfig"); n != 1 { // only the test's own put
		t.Fatalf("PutProvisionedConcurrencyConfig calls = %d, want 1", n)
	}
	if n := e.lam.CallCount("PutFunctionConcurrency"); n != 1 {
		t.Fatalf("PutFunctionConcurrency calls = %d, want 1", n)
	}
	if n := e.lam.CallCount("DeleteProvisionedConcurrencyConfig") + e.lam.CallCount("DeleteFunctionConcurrency"); n != 0 {
		t.Fatalf("delete calls = %d, want 0", n)
	}
	wantWarning(t, rep, "info: ", "provisionedConcurrency of a is 20", "this deploy does not change it")
	if r, p := e.finalConcurrency(t); aws.ToInt32(r) != 7 || aws.ToInt32(p) != 20 {
		t.Fatalf("final reserved=%v provisioned=%v", aws.ToInt32(r), aws.ToInt32(p))
	}
}
