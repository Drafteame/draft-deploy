package cancel

import (
	"os"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/outcome/outcometest"
)

// The cancel command writes cancelled to the outcome file, through the real command and the real canceller on the fakes.
func TestCancelCommandWritesTheOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		ci   bool
	}{{"cancelled", true}, {"cancelled_laptop", false}} {
		t.Run(tc.name, func(t *testing.T) {
			withFakes(t)
			path := outcometest.Setenv(t, tc.ci)
			t.Setenv("GITHUB_ACTOR", "octocat")
			t.Setenv("GITHUB_TRIGGERING_ACTOR", "octocat")
			if _, _, err := run(t, "--service-name", "orders", "--stage", "prod", "--reason", "wrong package"); err != nil {
				t.Fatal(err)
			}
			outcometest.Golden(t, tc.name, outcometest.Read(t, path, nil))
		})
	}
}

// A refused cancel leaves no outcome, and a stale file of an earlier command is gone.
func TestCancelCommandRemovesTheStaleOutcome(t *testing.T) {
	withFakes(t)
	path := outcometest.Setenv(t, true)
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run(t, "--service-name", "orders", "--stage", "prod"); err == nil {
		t.Fatal("a cancel with no reason must be refused")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the outcome file of the earlier command is still there: %v", err)
	}
}
