package takeover

import (
	"os"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome/outcometest"
)

// The takeover command writes took_over to the outcome file, through the real command and the real takeover on the fakes.
func TestTakeoverCommandWritesTheOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		ci   bool
	}{{"took_over", true}, {"took_over_laptop", false}} {
		t.Run(tc.name, func(t *testing.T) {
			st, gh := seed(t, awsapi.RunCompleted)
			path := outcometest.Setenv(t, tc.ci)
			if out, err := execute(t, st, gh, base...); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			outcometest.Golden(t, tc.name, outcometest.Read(t, path, nil))
		})
	}
}

// Nothing taken (the run is still running) writes no outcome, and a stale file of an earlier command is gone.
func TestTakeoverCommandRemovesTheStaleOutcome(t *testing.T) {
	st, gh := seed(t, awsapi.RunInProgress)
	gh.SetCancelCompletes(false)
	path := outcometest.Setenv(t, true)
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = execute(t, st, gh, base...)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the outcome file is still there: %v", err)
	}
}
