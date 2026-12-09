package adopt

import (
	"os"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/outcome/outcometest"
)

// The adopt command writes adopted to the outcome file, through the real command and the real adopt on the fakes. The actor is the
// hash the operation records, never the login.
func TestAdoptCommandWritesTheOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		ci   bool
	}{{"adopted", true}, {"adopted_laptop", false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			path := outcometest.Setenv(t, tc.ci)
			enable(t, "octocat")
			if out, _, err := execute(t, args("--reason", "alias moved by hand")...); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			got := outcometest.Read(t, path, map[string]string{h.opID: "<op>"})
			if strings.Contains(string(got), "octocat") {
				t.Fatalf("the outcome carries the login of the actor: %s", got)
			}
			outcometest.Golden(t, tc.name, got)
		})
	}
}

// An adopt that is refused writes no outcome, and a stale file of an earlier command is gone.
func TestAdoptCommandRemovesTheStaleOutcome(t *testing.T) {
	setup(t)
	path := outcometest.Setenv(t, true)
	enable(t, "octocat")
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, args()...); err == nil {
		t.Fatal("an adopt with no reason must be refused")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the outcome file of the earlier command is still there: %v", err)
	}
}
