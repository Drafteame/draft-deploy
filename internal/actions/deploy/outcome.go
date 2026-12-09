package deploy

import (
	"time"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
)

// processStart is when this process began: the duration of the deploy the outcome reports (package, wait and rollout included).
var processStart = time.Now()

// EnvOutcomeFile names the outcome file (outcome.json). Without it the file is written next to the result file.
const EnvOutcomeFile = run.EnvOutcomeFile

// outcomePath is where outcome.json goes: DRAFT_DEPLOY_OUTCOME_FILE, or draft-deploy-outcome.json in the directory of the
// result file; empty (nothing written) when neither is set.
func (r *Recovery) outcomePath() string { return run.OutcomePath(r.env) }

// outcomeEnv is where the links of the outcome point to, from the CI environment.
func (r *Recovery) outcomeEnv(in run.Input) outcome.Env {
	return run.OutcomeEnv(r.env, in.ReleaseVersion, time.Since(processStart))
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
