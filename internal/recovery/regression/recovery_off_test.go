package regression

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

const module = "github.com/Drafteame/draft-deploy"

// TestResolveWithoutRecoveryConfigIsDisabled: with no flags and no environment
// (or empty ones) the recoverable mode resolves to "off" without an error, so a
// caller that gates on Enabled() takes the main path.
func TestResolveWithoutRecoveryConfigIsDisabled(t *testing.T) {
	blank := func(string) string { return "" }
	spaces := func(string) string { return "   " }
	for name, tc := range map[string]struct {
		flags  recovery.Config
		getenv func(string) string
	}{
		"zero flags, empty env":          {recovery.Config{}, blank},
		"empty flags, empty env":         {recovery.Config{StateTable: "", PackageBucket: "", RequestID: ""}, blank},
		"empty flags, blank-only env":    {recovery.Config{}, spaces},
		"blank-only flags, empty env":    {recovery.Config{StateTable: " ", PackageBucket: "\t", RequestID: " "}, blank},
		"request id alone is not a mode": {recovery.Config{RequestID: "r-1"}, blank},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := recovery.Resolve(tc.flags, tc.getenv)
			if err != nil {
				t.Fatalf("Resolve returned an error: %v", err)
			}
			if cfg.Enabled() {
				t.Fatalf("recoverable mode is enabled with no configuration: %+v", cfg)
			}
			if b := recovery.ResolveBucket(tc.flags, tc.getenv); b != "" {
				t.Errorf("ResolveBucket = %q, want empty", b)
			}
		})
	}
	if id := recovery.ResolveRequestID(recovery.Config{}, blank); id != "" {
		t.Errorf("ResolveRequestID = %q, want empty", id)
	}
}

// TestDefaultDeployPathDoesNotDependOnRecovery: the packages a default deploy
// runs on (the deployer and what it and Exec build on) must not import
// internal/recovery/..., so the recoverable engine cannot change them by being
// linked in. internal/actions/deploy is deliberately absent: once G1 wires the
// flags it imports recovery on purpose, behind Enabled().
func TestDefaultDeployPathDoesNotDependOnRecovery(t *testing.T) {
	roots := []string{
		"internal/deployer", "internal/httpapi", "internal/resources", "internal/config",
		"internal/pkg/aws", "internal/pkg/build", "internal/pkg/pkl", "internal/pkg/exec",
		"internal/pkg/log", "internal/pkg/format",
	}
	args := []string{"list", "-deps", "-f", "{{.ImportPath}}"}
	for _, r := range roots {
		args = append(args, module+"/"+r)
	}
	cmd := exec.Command("go", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	deps := strings.Fields(stdout.String())
	if !contains(deps, module+"/internal/deployer") {
		t.Fatalf("go list did not report internal/deployer; got %d packages", len(deps))
	}
	for _, d := range deps {
		if d == module+"/internal/recovery" || strings.HasPrefix(d, module+"/internal/recovery/") {
			t.Errorf("the default deploy path depends on %s", d)
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// TestGoldenIsFromMain keeps the provenance honest: the golden directory names
// the origin/main SHA it was captured from and covers every scenario.
func TestGoldenIsFromMain(t *testing.T) {
	sha, err := os.ReadFile("testdata/golden/MAIN_SHA")
	if err != nil {
		t.Fatalf("testdata/golden/MAIN_SHA: %v", err)
	}
	if s := strings.TrimSpace(string(sha)); len(s) != 40 {
		t.Fatalf("MAIN_SHA must be a full 40-char SHA, got %q", s)
	}
	for _, sc := range scenarios {
		if _, err := os.Stat(goldenPath(sc.name)); err != nil {
			t.Errorf("scenario %q has no golden: %v", sc.name, err)
		}
	}
	entries, _ := os.ReadDir("testdata/golden")
	for _, e := range entries {
		if e.Name() == "MAIN_SHA" {
			continue
		}
		found := false
		for _, sc := range scenarios {
			if e.Name() == sc.name+".json" {
				found = true
			}
		}
		if !found {
			t.Errorf("stray golden file %s with no scenario", e.Name())
		}
	}
}
