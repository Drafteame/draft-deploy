package outcome_test

import (
	"encoding/json"
	"fmt"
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
	env := outcome.Env{RunURL: "https://github.com/o/r/actions/runs/1", TraceID: "abc", RunID: "4815", Attempt: "2", Version: "sha1"}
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
	if links["run"] != env.RunURL || links["trace"] != "https://app.datadoghq.com/ci/pipeline-executions?query=@ci.pipeline.id:4815-2" || !strings.Contains(links["logs"].(string), "service%3Asvc") {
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

// The spans of a deploy go to CI Visibility, so the trace link is the pipeline execution of the GitHub run; without a run
// (a laptop) there is no trace link at all.
func TestTraceLinkIsThePipelineExecutionAndNeedsARun(t *testing.T) {
	laptop := outcome.Build(outcome.Busy, outcome.Facts{Service: "svc", Stage: "dev"}, 5, nil, nil, outcome.Env{TraceID: "abc"})
	if laptop.Links.Trace != "" {
		t.Fatalf("trace link without a run = %q, want none", laptop.Links.Trace)
	}
	ci := outcome.Build(outcome.Busy, outcome.Facts{Service: "svc", Stage: "dev"}, 5, nil, nil, outcome.Env{RunID: "99", DDSite: "datadoghq.eu"})
	if want := "https://app.datadoghq.eu/ci/pipeline-executions?query=@ci.pipeline.id:99-1"; ci.Links.Trace != want {
		t.Fatalf("trace link = %q, want %q (attempt defaults to 1)", ci.Links.Trace, want)
	}
}

// Neither busy, interrupted nor blocked.other send the developer to a takeover: resume and rollback take the reservation
// themselves, so the action names those two with their exact commands.
func TestRecoveryActionsNameResumeAndRollback(t *testing.T) {
	f := outcome.Facts{Service: "svc", Stage: "dev"}
	for _, id := range []outcome.ID{outcome.Busy, outcome.Interrupted, outcome.BlockedOther} {
		a := outcome.Build(id, f, 2, nil, nil, outcome.Env{}).Action
		for _, want := range []string{"`draft-deploy status --service-name svc --stage dev`", "`draft-deploy resume --service-name svc --stage dev`", "`draft-deploy rollback --service-name svc --stage dev`"} {
			if !strings.Contains(a, want) {
				t.Errorf("%s action %q lacks %s", id, a, want)
			}
		}
		if strings.Contains(a, "takeover") {
			t.Errorf("%s action %q still mentions takeover", id, a)
		}
	}
}

// Nothing moved and the functions are on several versions: one line with the count, and only the function the deploy stopped on by name.
func TestStateLineNothingMovedIsOneLine(t *testing.T) {
	var state []outcome.Function
	for i := 0; i < 35; i++ {
		state = append(state, outcome.Function{Name: fmt.Sprintf("fn%02d", i), From: fmt.Sprint(100 + i)})
	}
	f := outcome.Facts{Service: "osb-tickets", Stage: "dev", Operation: "op-1", State: state}
	if got, want := outcome.Build(outcome.Interrupted, f, 4, nil, nil, outcome.Env{}).Impact, "Nothing changed: 35 functions unchanged."; got != want {
		t.Fatalf("impact = %q, want %q", got, want)
	}
	f.Function = "fn07"
	o := outcome.Build(outcome.Interrupted, f, 4, nil, nil, outcome.Env{})
	if want := "Nothing changed: 34 functions unchanged, fn07 interrupted."; o.Impact != want {
		t.Fatalf("impact = %q, want %q", o.Impact, want)
	}
	two := outcome.Facts{Function: "a", State: []outcome.Function{{Name: "a", From: "4"}, {Name: "b", From: "7"}}}
	if got, want := outcome.Build(outcome.Interrupted, two, 4, nil, nil, outcome.Env{}).Impact, "Nothing changed: 1 function unchanged, a interrupted."; got != want {
		t.Fatalf("impact = %q, want %q", got, want)
	}
	if strings.Contains(o.Impact, "fn08") || len(o.Impact) > 80 {
		t.Fatalf("impact lists the functions: %q", o.Impact)
	}
	if want := "Resume to finish the deploy, or roll back to stay on the live versions. New deploys wait until then."; o.Action != want {
		t.Fatalf("action = %q, want %q", o.Action, want)
	}
}

// The state line names every function that moved; with several previous versions the action does not pick one.
func TestStateLineOfSeveralFunctions(t *testing.T) {
	f := outcome.Facts{Service: "svc", Stage: "dev", Operation: "op-1", State: []outcome.Function{
		{Name: "a", From: "4", To: "5", Percent: 50}, {Name: "b", From: "7", To: "8", Percent: 100}, {Name: "c", From: "2"}}}
	o := outcome.Build(outcome.Interrupted, f, 4, nil, nil, outcome.Env{})
	if want := "Live traffic is split: a 50% on v5 (new) · 50% on v4 (previous); b 100% on v8 (new). Other functions unchanged."; o.Impact != want {
		t.Fatalf("impact = %q, want %q", o.Impact, want)
	}
	if want := "Resume to finish the rollout, or roll back to the previous versions. New deploys wait until then."; o.Action != want {
		t.Fatalf("action = %q, want %q", o.Action, want)
	}
	still := outcome.Facts{Operation: "op-1", State: []outcome.Function{{Name: "a", From: "4"}, {Name: "b", From: "7"}}}
	if got := outcome.Build(outcome.Interrupted, still, 4, nil, nil, outcome.Env{}).Impact; got != "Nothing changed: 2 functions unchanged." {
		t.Fatalf("impact = %q", got)
	}
	none := outcome.Facts{State: []outcome.Function{{Name: "a", From: "4"}}}
	if got := outcome.Build(outcome.Interrupted, none, 4, nil, nil, outcome.Env{}).Action; got != "Nothing to recover: deploy again." {
		t.Fatalf("action without an operation = %q", got)
	}
}
