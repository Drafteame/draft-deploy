package run

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
)

func completeSnapshot() model.FunctionSnapshot {
	latest := model.PublishedConfig{
		Runtime: "provided.al2023", Handler: "bootstrap", Role: "arn:aws:iam::1:role/r", MemoryMB: 128, TimeoutSec: 10,
		Architectures: []string{"arm64"}, EphemeralStorageMB: 512, Tracing: "PassThrough", Env: map[string]string{"K": "v"},
	}
	return model.FunctionSnapshot{Name: "f", Exists: true, RevisionID: "rev-1", Published: latest, Latest: latest}
}

func TestBaselineSettingsFromCompleteSnapshot(t *testing.T) {
	s, err := BaselineSettings("f", completeSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if s.EphemeralMB != 512 || s.Tracing != "PassThrough" || s.Architecture != "arm64" || s.Env["K"] != "v" || s.SnapStart != "None" {
		t.Fatalf("settings = %+v", s)
	}
}

// TestBaselineSettingsFailsClearlyOnAnIncompleteSnapshot is the test that tells
// when the snapshot lacks what the complete baseline needs: it names the fields.
func TestBaselineSettingsFailsClearlyOnAnIncompleteSnapshot(t *testing.T) {
	fs := completeSnapshot()
	fs.Latest = model.PublishedConfig{}
	fs.RevisionID = ""
	_, err := BaselineSettings("f", fs)
	var inc *IncompleteSnapshotError
	if !errors.As(err, &inc) || !errors.Is(err, ErrIncompleteSnapshot) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "latest") || !strings.Contains(err.Error(), "revisionId") || !strings.Contains(err.Error(), "ephemeralStorageMb") {
		t.Fatalf("the message must name the missing fields: %v", err)
	}
}

// l1RoundLanded flips to true when L1 reads Latest, VersionCodeSHA256,
// EphemeralStorageMB, Tracing and the other new fields (and, per the decision on
// env values, the env keys and the RevisionId of the published config). Until
// then the test below is skipped with the reason; once it is true the test runs
// against the real observation and fails clearly if a field is missing.
const l1RoundLanded = true

func TestL1SnapshotCarriesBaselineFields(t *testing.T) {
	if !l1RoundLanded {
		t.Skip("PENDING L1 round: observe does not read Latest/EphemeralStorageMB/Tracing/... yet; flip l1RoundLanded when it does")
	}
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard()
	snap, err := observe.Observe(t.Context(), e.lam, "live", e.targets())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BaselineSettings("a", snap.Functions["a"]); err != nil {
		t.Fatalf("L1 snapshot cannot build the baseline configuration: %v", err)
	}
}

// TestRealL1ObservationBuildsThePlan: with the real L1 (no test enrichment) an
// existing function that needs a PUBLISH_VERSION gets its plan.
func TestRealL1ObservationBuildsThePlan(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := e.deps()
	d.Observe = nil // the real L1
	s, err := Run(t.Context(), d, e.input(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finish(nil)
	if s.Plan.Info.ChangedCode != 1 {
		t.Fatalf("info = %+v", s.Plan.Info)
	}
}

func tracingManifest(mode string) model.ManifestFunction {
	cfg := map[string]model.ManifestField{}
	if mode != "" {
		cfg["tracing"] = model.ManifestField{Action: model.FieldSet, Value: mode}
	}
	return model.ManifestFunction{Name: "svc-dev-a", Config: cfg}
}

func TestCreatedBaselineTracingFollowsTheManifestAndDefaultsToPassThrough(t *testing.T) {
	if got := createdBaseline(tracingManifest("")).Tracing; got != "PassThrough" {
		t.Fatalf("tracing = %q, want PassThrough", got)
	}
	if got := createdBaseline(tracingManifest("Active")).Tracing; got != "Active" {
		t.Fatalf("tracing = %q, want Active", got)
	}
}

func TestChangeSettingsCarriesTracingOnlyWhenItChanged(t *testing.T) {
	if got := changeSettings(tracingManifest("Active"), []string{"tracing"}).Tracing; got != "Active" {
		t.Fatalf("tracing = %q, want Active", got)
	}
	if got := changeSettings(tracingManifest("Active"), []string{"memorySize"}).Tracing; got != "" {
		t.Fatalf("tracing = %q, want empty (preserve)", got)
	}
}
