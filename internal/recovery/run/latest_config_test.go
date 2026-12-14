package run

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// latestDeploy seeds a migrated service whose function "a" has been edited in
// the console (edit changes $LATEST only), then deploys the same code with the
// manifest cfg. It returns the report, the version the alias serves and the
// version it served before.
func latestDeploy(t *testing.T, cfg map[string]model.ManifestField, edit *lambdaUpdate) (*Report, string, string, *env) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	before := e.aliasVersion(t, "a")
	if edit != nil {
		e.setLatestConfig(e.names["a"], *edit)
	}
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	rep, err := Deploy(t.Context(), e.execDeps(), in)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("deploy: %v, %+v, want SUCCEEDED", err, rep)
	}
	return &rep, e.aliasVersion(t, "a"), before, e
}

func (e *env) versionConfig(t *testing.T, key, version string) (memory int32, timeout int32, env map[string]string) {
	t.Helper()
	out, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: ptr(e.names[key]), Qualifier: ptr(version)})
	if err != nil || out.Configuration == nil {
		t.Fatalf("GetFunction %s:%s: %v", key, version, err)
	}
	c := out.Configuration
	if c.Environment != nil {
		env = c.Environment.Variables
	}
	return ptrOr(c.MemorySize), ptrOr(c.Timeout), env
}

func ptrOr(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}

func (e *env) baselinePublished(t *testing.T, key string) model.PublishedConfig {
	t.Helper()
	st := e.state(t)
	doc, err := e.bl.Get(t.Context(), rService, rStage, refOf(st))
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	return doc.Snapshot.Functions[key].Published
}

// $LATEST changed in the console (256) while the deploy ships new code (code-a2 over
// code-a): the version the alias serves has the manifest configuration (128), the
// baseline stores it and the report names the field.
func TestLatestConfigChangedInConsoleIsOverwrittenByTheManifest(t *testing.T) {
	t.Parallel()
	rep, v, before, e := latestDeploy(t, nil, &lambdaUpdate{MemorySize: ptr(int32(256))})
	if v == before || v == "" {
		t.Fatalf("alias serves %q, want a new version (before %q)", v, before)
	}
	if mem, _, _ := e.versionConfig(t, "a", v); mem != 128 {
		t.Fatalf("published memory = %d, want the manifest's 128", mem)
	}
	if mem, _, _ := e.versionConfig(t, "a", "$LATEST"); mem != 128 {
		t.Fatalf("$LATEST memory = %d, want the manifest's 128", mem)
	}
	if got := e.baselinePublished(t, "a").MemoryMB; got != 128 {
		t.Fatalf("baseline memory = %d, want 128", got)
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "memorySize") || strings.Contains(rep.Warnings[0], "256") {
		t.Fatalf("warnings = %q, want one naming memorySize and no value", rep.Warnings)
	}
}

func TestLatestConfigSeveralFieldsChanged(t *testing.T) {
	t.Parallel()
	rep, v, _, e := latestDeploy(t, nil, &lambdaUpdate{MemorySize: ptr(int32(256)), Timeout: ptr(int32(77))})
	if mem, to, _ := e.versionConfig(t, "a", v); mem != 128 || to != 10 {
		t.Fatalf("published memory/timeout = %d/%d, want 128/10", mem, to)
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "memorySize, timeout") {
		t.Fatalf("warnings = %q, want one naming memorySize, timeout", rep.Warnings)
	}
}

// Environment values never reach the report: not the one in $LATEST, not the
// manifest's.
func TestLatestConfigEnvDifferenceNeverLeaksValues(t *testing.T) {
	t.Parallel()
	const consoleSecret = "C0NS0LE_secret_value"
	cfg := baseConfig()
	cfg["environment"] = set(map[string]string{"API_KEY": rSecret})
	edit := &lambdaUpdate{Environment: &lambdatypes.Environment{Variables: map[string]string{"API_KEY": consoleSecret, consoleSecret: consoleSecret}}}
	rep, v, _, e := latestDeploy(t, cfg, edit)
	if _, _, env := e.versionConfig(t, "a", v); env["API_KEY"] != rSecret || len(env) != 1 {
		t.Fatalf("published env keys = %d, want the manifest's single variable", len(env))
	}
	raw, _ := json.Marshal(rep)
	for _, s := range []string{rSecret, consoleSecret} {
		if strings.Contains(string(raw), s) {
			t.Fatalf("the report carries an environment value: %s", raw)
		}
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "environment") {
		t.Fatalf("warnings = %q, want one naming environment", rep.Warnings)
	}
}

// Same code, $LATEST edited, another function changes: the deploy succeeds, the
// function whose code did not change keeps its version (a publish would return
// the same version and the alias move would fail) and the report names the field.
func TestLatestConfigChangeWithoutNewVersionDoesNotFailTheDeploy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	beforeA, beforeB := e.aliasVersion(t, "a"), e.aliasVersion(t, "b")
	e.setLatestConfig(e.names["a"], lambdaUpdate{MemorySize: ptr(int32(256))})
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b2"})
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	rep, err := Deploy(t.Context(), e.execDeps(), in)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("deploy: %v, %+v, want SUCCEEDED", err, rep)
	}
	if v := e.aliasVersion(t, "a"); v != beforeA {
		t.Fatalf("a serves %q, want it untouched (%q)", v, beforeA)
	}
	if v := e.aliasVersion(t, "b"); v == beforeB {
		t.Fatalf("b still serves %q", v)
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "memorySize") || strings.Contains(rep.Warnings[0], "256") {
		t.Fatalf("warnings = %q, want one naming memorySize and no value", rep.Warnings)
	}
}

// $LATEST equals the manifest: no config step, no warning, exactly one new version.
func TestLatestConfigEqualToManifestAddsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	rep, err := Deploy(t.Context(), e.execDeps(), in)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("deploy: %v, %+v", err, rep)
	}
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Kind == model.StepUpdatePublishedConfig {
			t.Fatalf("unexpected %s step: $LATEST equals the manifest", r.Kind)
		}
	}
	if len(rep.Warnings) != 0 {
		t.Fatalf("warnings = %q, want none", rep.Warnings)
	}
}

// Only the code of $LATEST changed (same configuration): the deploy is the
// plain code deploy, with no config step and no warning.
func TestLatestCodeOnlyChangeStillWorks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	before := e.aliasVersion(t, "a")
	if _, err := e.lam.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: ptr(e.names["a"]), ZipFile: []byte("code-console")}); err != nil {
		t.Fatal(err)
	}
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	rep, err := Deploy(t.Context(), e.execDeps(), in)
	if err != nil || rep.ExitCode != ExitOK || len(rep.Warnings) != 0 {
		t.Fatalf("deploy: %v, %+v", err, rep)
	}
	if v := e.aliasVersion(t, "a"); v == before {
		t.Fatalf("alias still serves %q", v)
	}
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Kind == model.StepUpdatePublishedConfig {
			t.Fatalf("unexpected %s step", r.Kind)
		}
	}
}
