package deploy

import (
	"context"
	"fmt"
	"time"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/summary"
)

// summaryReadTimeout bounds the ledger read of the summary: the run is over, so a slow read only delays the report.
const summaryReadTimeout = 20 * time.Second

// writeSummary writes the deploy summary (DRAFT_DEPLOY_SUMMARY_FILE as JSON, GITHUB_STEP_SUMMARY as markdown) from the
// ledger rows of the operation. It only reads the ledger and never changes the exit code or the outcome: a failure is a warning.
func (r *Recovery) writeSummary(rr recoveryRun, rep run.Report, in run.Input) {
	jsonPath := r.env(summary.EnvFile)
	mdPath := r.env("GITHUB_STEP_SUMMARY")
	if (jsonPath == "" && mdPath == "") || rr.ledger == nil || rep.OperationID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), summaryReadTimeout)
	defer cancel()
	op, err := rr.ledger.GetOp(ctx, rr.pk, rep.OperationID)
	if err != nil {
		log.Warnf("recoverable deploy: deploy summary not written, reading the operation: %v", err)
		return
	}
	steps, err := rr.ledger.ListSteps(ctx, rr.pk, rep.OperationID)
	if err != nil {
		log.Warnf("recoverable deploy: deploy summary not written, reading the ledger: %v", err)
		return
	}
	s := summary.Build(summary.Input{
		Service: in.Service, Stage: in.Stage, Result: rep.Result, FailReason: rep.FailReason, OperationID: rep.OperationID,
		Skipped: len(rep.SkippedFunctions), Steps: steps, RunURL: r.runURL(),
		GenerationFrom: op.BaseGeneration, GenerationTo: rep.ClosedGeneration,
	})
	if jsonPath != "" {
		if werr := summary.Write(jsonPath, s); werr != nil {
			log.Warnf("recoverable deploy: %v", werr)
		}
	}
	if mdPath != "" {
		if werr := summary.AppendMarkdown(mdPath, s); werr != nil {
			log.Warnf("recoverable deploy: %v", werr)
		}
	}
}

// runURL is the link to the CI run, from the GitHub Actions environment; empty outside it.
func (r *Recovery) runURL() string {
	server, repo, id := r.env("GITHUB_SERVER_URL"), r.env("GITHUB_REPOSITORY"), r.env("GITHUB_RUN_ID")
	if server == "" || repo == "" || id == "" {
		return ""
	}
	return fmt.Sprintf("%s/%s/actions/runs/%s", server, repo, id)
}
