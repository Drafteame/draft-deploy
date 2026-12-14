package deploy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/run"
)

func TestOutcomeFileIsWrittenNextToTheResultFile(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{
		run.EnvResultFile:   filepath.Join(dir, "result.json"),
		"GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "Drafteame/api", "GITHUB_RUN_ID": "42",
	}
	r := &Recovery{Getenv: func(k string) string { return env[k] }}
	r.writeOutcome(errors.New("boom"), run.Report{ExitCode: 1, OperationID: "op-1"}, run.Input{Service: "svc", Stage: "dev"})
	b, err := os.ReadFile(filepath.Join(dir, "draft-deploy-outcome.json"))
	if err != nil {
		t.Fatal(err)
	}
	var o struct {
		ID    string               `json:"id"`
		Links struct{ Run string } `json:"links"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	if o.ID != "failed" || o.Links.Run != "https://github.com/Drafteame/api/actions/runs/42" {
		t.Fatalf("outcome = %+v", o)
	}
	env[EnvOutcomeFile] = filepath.Join(dir, "custom.json")
	r.writeOutcome(nil, run.Report{Result: "SUCCEEDED"}, run.Input{Service: "svc", Stage: "dev"})
	if _, err := os.Stat(filepath.Join(dir, "custom.json")); err != nil {
		t.Fatal("DRAFT_DEPLOY_OUTCOME_FILE was not honored:", err)
	}
}

// The trace link is the pipeline execution of the run: only in GitHub Actions. A laptop that exports a GITHUB_RUN_ID (the
// recovery commands need a real, completed one) must not get a link to a pipeline that is not this deploy.
func TestOutcomeEnvLinksTheTraceOnlyInGitHubActions(t *testing.T) {
	env := map[string]string{"GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "2"}
	r := &Recovery{Getenv: func(k string) string { return env[k] }}
	if got := r.outcomeEnv(run.Input{}); got.RunID != "" {
		t.Fatalf("laptop: run id %q, want none", got.RunID)
	}
	env["GITHUB_ACTIONS"] = "true"
	if got := r.outcomeEnv(run.Input{}); got.RunID != "42" || got.Attempt != "2" {
		t.Fatalf("CI: run %q attempt %q, want 42 and 2", got.RunID, got.Attempt)
	}
}
