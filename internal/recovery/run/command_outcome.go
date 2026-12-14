package run

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
)

// EnvOutcomeFile names the outcome file (outcome.json). Without it the file is written next to the result file.
const EnvOutcomeFile = "DRAFT_DEPLOY_OUTCOME_FILE"

// processStart is when this process began: the duration a command reports.
var processStart = time.Now()

// OutcomePath is where outcome.json goes: DRAFT_DEPLOY_OUTCOME_FILE, or draft-deploy-outcome.json in the directory of the result
// file (DRAFT_DEPLOY_RESULT_FILE); empty (nothing written) when neither is set.
func OutcomePath(getenv func(string) string) string {
	if p := getenv(EnvOutcomeFile); p != "" {
		return p
	}
	if rf := getenv(EnvResultFile); rf != "" {
		return filepath.Join(filepath.Dir(rf), "draft-deploy-outcome.json")
	}
	return ""
}

// OutcomeEnv is where the links of an outcome point to, from the CI environment: the run, the Datadog site and, only in GitHub
// Actions, the trace of the run.
func OutcomeEnv(getenv func(string) string, version string, duration time.Duration) outcome.Env {
	env := outcome.Env{DDSite: getenv("DD_SITE"), Version: version, Duration: duration}
	server, repo, id := strings.TrimRight(getenv("GITHUB_SERVER_URL"), "/"), getenv("GITHUB_REPOSITORY"), getenv("GITHUB_RUN_ID")
	if server != "" && repo != "" && id != "" {
		env.RunURL = server + "/" + repo + "/actions/runs/" + id
	}
	// The trace link is the pipeline execution of this run: only in GitHub Actions. From a laptop GITHUB_RUN_ID is the id of
	// some other run and the link would lead to a pipeline that has nothing to do with this command.
	if id != "" && getenv("GITHUB_ACTIONS") == "true" {
		env.RunID, env.Attempt = id, getenv("GITHUB_RUN_ATTEMPT")
	}
	return env
}

// ClearOutcomeFile removes the outcome file of an earlier command: a stale file must never be read as the result of this one.
func ClearOutcomeFile(getenv func(string) string) {
	if p := OutcomePath(getenv); p != "" {
		_ = os.Remove(p)
	}
}

// WriteCommandOutcome writes outcome.json for a recovery command (rollback, revert, adopt, takeover, cancel) that ended well. It
// never changes the exit code: a file that cannot be written is a warning.
func WriteCommandOutcome(getenv func(string) string, id outcome.ID, f outcome.Facts, exit int, warnings []string, fns []outcome.Function) {
	path := OutcomePath(getenv)
	if path == "" {
		return
	}
	o := outcome.Build(id, f, exit, warnings, fns, OutcomeEnv(getenv, "", time.Since(processStart)))
	if err := outcome.Write(path, o); err != nil {
		log.Warnf("outcome: %v", err)
	}
}

// ShortFunction drops the "<service>-<stage>-" prefix of an AWS function name.
func ShortFunction(name, service, stage string) string { return shortFunction(name, service, stage) }
