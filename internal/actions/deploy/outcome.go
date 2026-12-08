package deploy

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
)

// processStart is when this process began: the duration of the deploy the outcome reports (package, wait and rollout included).
var processStart = time.Now()

// EnvOutcomeFile names the outcome file (outcome.json). Without it the file is written next to the result file.
const EnvOutcomeFile = "DRAFT_DEPLOY_OUTCOME_FILE"

// outcomePath is where outcome.json goes: DRAFT_DEPLOY_OUTCOME_FILE, or draft-deploy-outcome.json in the directory of the
// result file; empty (nothing written) when neither is set.
func (r *Recovery) outcomePath() string {
	if p := r.env(EnvOutcomeFile); p != "" {
		return p
	}
	if rf := r.env(run.EnvResultFile); rf != "" {
		return filepath.Join(filepath.Dir(rf), "draft-deploy-outcome.json")
	}
	return ""
}

// outcomeEnv is where the links of the outcome point to, from the CI environment.
func (r *Recovery) outcomeEnv(in run.Input) outcome.Env {
	env := outcome.Env{DDSite: r.env("DD_SITE"), Version: in.ReleaseVersion, Duration: time.Since(processStart)}
	server, repo, id := strings.TrimRight(r.env("GITHUB_SERVER_URL"), "/"), r.env("GITHUB_REPOSITORY"), r.env("GITHUB_RUN_ID")
	if server != "" && repo != "" && id != "" {
		env.RunURL = server + "/" + repo + "/actions/runs/" + id
	}
	// The trace link is the pipeline execution of this run: only in GitHub Actions. From a laptop GITHUB_RUN_ID is the id of
	// some other run and the link would lead to a pipeline that has nothing to do with this deploy.
	if id != "" && r.env("GITHUB_ACTIONS") == "true" {
		env.RunID, env.Attempt = id, r.env("GITHUB_RUN_ATTEMPT")
	}
	return env
}

// writeOutcome writes outcome.json, the catalog message of how the deploy ended. It never changes the exit code.
func (r *Recovery) writeOutcome(err error, rep run.Report, in run.Input) {
	path := r.outcomePath()
	if path == "" {
		return
	}
	o := run.BuildOutcome(err, rep, in.Service, in.Stage, r.outcomeEnv(in))
	if werr := outcome.Write(path, o); werr != nil {
		log.Warnf("recoverable deploy: %v", werr)
	}
}
