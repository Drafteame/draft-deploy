package outcome_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
)

func TestEveryOutcomeHasAWholeMessage(t *testing.T) {
	f := outcome.Facts{Service: "svc", Stage: "dev", Function: "fn"}
	for _, id := range outcome.IDs() {
		o := outcome.Build(id, f, 1, nil, nil, outcome.Env{})
		if o.ID != id || o.Title == "" || o.Why == "" || (o.Action == "" && o.Severity != outcome.SeverityNotice) || o.Severity == "" || o.Links.Runbook == "" {
			t.Errorf("%s: incomplete outcome %+v", id, o)
		}
		for _, s := range []string{o.Title, o.Why, o.Action} {
			for _, r := range s {
				if r > 127 && r != '…' {
					t.Errorf("%s: %q is not plain English", id, s)
					break
				}
			}
		}
	}
}

// The action of a no-data rollback in a strict stage is never "push again": the code did not necessarily break.
func TestNoDataActionInProdIsNotPushAgain(t *testing.T) {
	o := outcome.Build(outcome.RolledBackNoData, outcome.Facts{Service: "svc", Stage: "prod", Function: "fn"}, 3, nil, nil, outcome.Env{})
	if strings.Contains(strings.ToLower(o.Action), "push") {
		t.Fatalf("action %q must not tell prod to push again", o.Action)
	}
	if want := "Check the logs and metrics of the green version, then re-deploy or call platform."; o.Action != want {
		t.Fatalf("action = %q, want %q", o.Action, want)
	}
}

func TestOutcomeJSONShape(t *testing.T) {
	env := outcome.Env{RunURL: "https://github.com/o/r/actions/runs/1", TraceID: "abc", Version: "sha1"}
	o := outcome.Build(outcome.Busy, outcome.Facts{Service: "svc", Stage: "dev", HolderOp: "op-1", HolderRun: "7"}, 5, nil, nil, env)
	path := filepath.Join(t.TempDir(), "outcome.json")
	if err := outcome.Write(path, o); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"schemaVersion", "id", "severity", "title", "why", "action", "exitCode", "warnings", "links"} {
		if _, ok := got[k]; !ok {
			t.Errorf("outcome.json lacks %q: %s", k, b)
		}
	}
	if w, _ := got["warnings"].([]any); w == nil {
		t.Errorf("warnings must be an empty array, not absent or null: %s", b)
	}
	links := got["links"].(map[string]any)
	if links["run"] != env.RunURL || !strings.Contains(links["trace"].(string), "/apm/trace/abc") || !strings.Contains(links["logs"].(string), "service%3Asvc") {
		t.Errorf("links = %v", links)
	}
}

// A superseded deploy tells how to deploy the older commit on purpose: a manual redeploy with an explicit version passes --allow-older.
func TestSupersededActionMentionsTheManualRedeploy(t *testing.T) {
	o := outcome.Build(outcome.Superseded, outcome.Facts{Service: "svc", Stage: "dev", LiveSHA: "0123456789abcdef"}, 0, nil, nil, outcome.Env{})
	if !strings.Contains(o.Action, "--allow-older") || o.Action != "To deploy this older commit on purpose, start a manual redeploy with an explicit version (it passes --allow-older)." {
		t.Fatalf("action = %q, want only the --allow-older manual redeploy", o.Action)
	}
}

// The impact and what lines answer, in order, "were users affected?" and "what failed?" with the number that decided.
func TestImpactAndWhat(t *testing.T) {
	for _, tc := range []struct {
		name         string
		id           outcome.ID
		f            outcome.Facts
		impact, kind string
		what         string
	}{
		{"preflight", outcome.PreflightFailed, outcome.Facts{Function: "tracehttp", Version: "405", LiveVersion: "404", Detail: "HTTP 500"},
			"No users affected · v404 is still live", "none", "**tracehttp** v405 returned **HTTP 500** to its healthcheck"},
		{"preflight several", outcome.PreflightFailed, outcome.Facts{Function: "a", Version: "5", Detail: "HTTP 500", Also: []outcome.FailedFunction{{Function: "b"}}},
			"No users affected", "none", "**a** v5 and 1 more returned **HTTP 500** to its healthcheck"},
		{"rolled back errors", outcome.RolledBackErrors, outcome.Facts{Function: "fn", Version: "7", LiveVersion: "6", Percent: 20, ErrorRate: 0.032, Threshold: 0.0075},
			"Rolled back automatically · v6 is live again", "rolled_back", "**fn** v7 had **errors 3.2% > 0.75%** at 20% traffic"},
		{"rolled back healthcheck", outcome.RolledBackHealthcheck, outcome.Facts{Function: "fn", Version: "7", LiveVersion: "6", Percent: 50, Reason: "HTTP 500"},
			"Rolled back automatically · v6 is live again", "rolled_back", "**fn** v7 returned **HTTP 500** to its healthcheck at 50% traffic"},
		{"rolled back no data", outcome.RolledBackNoData, outcome.Facts{Function: "fn", Version: "7"},
			"Rolled back automatically", "rolled_back", "**fn** v7 had **no invocation data**"},
		{"rolled back no data after a grace", outcome.RolledBackNoData, outcome.Facts{Function: "fn", Version: "7", LiveVersion: "6", Hold: 180 * time.Second, HoldKind: "grace"},
			"Rolled back automatically \u00b7 v6 is live again", "rolled_back", "**fn** v7 had **no data after a 180 s grace**"},
		{"blocked", outcome.BlockedDrift, outcome.Facts{Function: "fn"},
			"New deploys are paused until someone recovers it", "paused", "fn is blocked: AWS changed outside draft-deploy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := outcome.Build(tc.id, tc.f, 1, nil, nil, outcome.Env{Duration: 252 * time.Second})
			if o.Impact != tc.impact || o.ImpactKind != tc.kind || o.What != tc.what || o.DurationSeconds != 252 {
				t.Fatalf("impact %q (%s), what %q, duration %d", o.Impact, o.ImpactKind, o.What, o.DurationSeconds)
			}
		})
	}
}
