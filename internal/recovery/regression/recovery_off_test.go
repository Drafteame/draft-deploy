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

// recoveryImporters are the only packages allowed to import internal/recovery/...
// (prefixes, relative to the module). They may do so only behind
// recovery.Resolve(...).Enabled(); a graph test cannot see that part, it is
// enforced by the per-feature tests of each command and by the golden above.
var recoveryImporters = []string{"internal/actions/", "cmd/"}

func goList(t *testing.T, tags string, format string, pkgs ...string) []string {
	t.Helper()
	args := []string{"list"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	args = append(args, "-f", format)
	args = append(args, pkgs...)
	cmd := exec.Command("go", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.Split(strings.TrimSpace(stdout.String()), "\n")
}

func isRecovery(pkg string) bool {
	return pkg == module+"/internal/recovery" || strings.HasPrefix(pkg, module+"/internal/recovery/")
}

// TestRecoveryImportersAreAllowlisted: no package outside internal/recovery
// imports internal/recovery/... unless it is under internal/actions/ or cmd/.
// It runs with and without the faultinject tag, so an import that exists only
// under that tag cannot slip through. Survives G1: wiring the flags into
// actions/deploy and the commands stays allowed, anything else does not.
func TestRecoveryImportersAreAllowlisted(t *testing.T) {
	for _, tags := range []string{"", "faultinject"} {
		t.Run("tags="+tags, func(t *testing.T) {
			lines := goList(t, tags, "{{.ImportPath}} {{join .Imports \" \"}}", module+"/...")
			checked := 0
			for _, line := range lines {
				f := strings.Fields(line)
				if len(f) == 0 || isRecovery(f[0]) {
					continue
				}
				checked++
				rel := strings.TrimPrefix(f[0], module+"/")
				allowed := false
				for _, pre := range recoveryImporters {
					if strings.HasPrefix(rel, pre) {
						allowed = true
					}
				}
				for _, imp := range f[1:] {
					if isRecovery(imp) && !allowed {
						t.Errorf("%s imports %s but only %v may", f[0], imp, recoveryImporters)
					}
				}
			}
			if checked < 10 {
				t.Fatalf("go list reported only %d packages; the check did not run", checked)
			}
		})
	}
}

// TestDefaultDeployPathDoesNotDependOnRecovery: the packages a default deploy
// runs on (the deployer and what it builds on) do not depend, even transitively,
// on internal/recovery/..., with and without the faultinject tag.
func TestDefaultDeployPathDoesNotDependOnRecovery(t *testing.T) {
	roots := []string{
		"internal/deployer", "internal/httpapi", "internal/resources", "internal/config",
		"internal/pkg/aws", "internal/pkg/build", "internal/pkg/pkl", "internal/pkg/exec",
		"internal/pkg/log", "internal/pkg/format",
	}
	pkgs := make([]string, len(roots))
	for i, r := range roots {
		pkgs[i] = module + "/" + r
	}
	for _, tags := range []string{"", "faultinject"} {
		t.Run("tags="+tags, func(t *testing.T) {
			deps := goList(t, tags, "{{.ImportPath}}", append([]string{"-deps"}, pkgs...)...)
			if !contains(deps, module+"/internal/deployer") {
				t.Fatalf("go list did not report internal/deployer; got %d packages", len(deps))
			}
			for _, d := range deps {
				if isRecovery(d) {
					t.Errorf("the default deploy path depends on %s", d)
				}
			}
		})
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
