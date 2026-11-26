package regression

import (
	"os"
	"strings"
	"testing"
)

// TestNoFlagsDeployMatchesMain: a deploy that does not use --state-table,
// --package-bucket or --request-id makes exactly the same ordered sequence of AWS
// calls, and returns the same result, as origin/main (golden in testdata/golden).
func TestNoFlagsDeployMatchesMain(t *testing.T) {
	checkScenarios(t)
}

// TestEmptyRecoveryFlagsDeployMatchesMain: the recovery flags present but empty
// (their environment variables set to the empty string, which is how an empty
// flag reaches the engine) are the same as not passing them.
func TestEmptyRecoveryFlagsDeployMatchesMain(t *testing.T) {
	if os.Getenv(goldenOutEnv) != "" {
		t.Skip("golden capture mode")
	}
	for _, name := range []string{"DRAFT_DEPLOY_STATE_TABLE", "DRAFT_DEPLOY_PACKAGE_BUCKET", "DRAFT_DEPLOY_REQUEST_ID"} {
		t.Setenv(name, "")
	}
	checkScenarios(t)
}

// TestGoldenIsFromMain keeps the provenance honest: the golden directory names
// the origin/main SHA it was captured from and covers every scenario.
func TestGoldenIsFromMain(t *testing.T) {
	if os.Getenv(goldenOutEnv) != "" {
		t.Skip("golden capture mode")
	}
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
}
