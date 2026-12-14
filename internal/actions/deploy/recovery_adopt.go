package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"

	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
)

// adoptDriftArgs are who and why of --adopt-drift, validated.
type adoptDriftArgs struct{ actor, reason string }

// adoptDriftArgs validates the --adopt-drift flags BEFORE any client is made or
// anything is compiled: --adopt-drift needs --reason and the actor of the CI run
// (GITHUB_ACTOR); --reason alone means nothing. Nil means the flag is off.
func (r *Recovery) adoptDriftArgs(opts Options) (*adoptDriftArgs, error) {
	reason := strings.TrimSpace(opts.AdoptReason)
	if !opts.AdoptDrift {
		if reason != "" && !opts.AllowIAMRemoval && !opts.AllowRouteRemoval {
			return nil, fmt.Errorf("--reason needs --adopt-drift, --allow-iam-removal or --allow-route-removal")
		}
		return nil, nil
	}
	// Who triggered THIS run (a re-run by someone else is theirs), then who started the
	// workflow.
	actor := strings.TrimSpace(r.env("GITHUB_TRIGGERING_ACTOR"))
	if actor == "" {
		actor = strings.TrimSpace(r.env("GITHUB_ACTOR"))
	}
	if reason == "" {
		return nil, fmt.Errorf("--adopt-drift needs --reason: what is in AWS is not adopted without saying why")
	}
	if err := recover.ValidateAdoptReason(opts.AdoptReason); err != nil {
		return nil, fmt.Errorf("--adopt-drift: %w", err)
	}
	if actor == "" {
		return nil, fmt.Errorf("--adopt-drift needs the actor of the CI run (GITHUB_ACTOR)")
	}
	if !actorOK(actor) {
		return nil, fmt.Errorf("--adopt-drift: the CI actor %q is not a GitHub login", actor)
	}
	return &adoptDriftArgs{actor: actor, reason: reason}, nil
}

// adoptDrift is the first half of `deploy --adopt-drift --reason` (recover.AdoptDrift):
// when AWS differs from the baseline and the service is free, what AWS holds becomes the
// baseline (signed, generation+1) and the deploy that follows starts from it. Any error
// stops the deploy before it starts: nothing was deployed.
func (r *Recovery) adoptDrift(ctx context.Context, rcfg recovery.Config, rr recoveryRun, clients *recovery.Clients, in run.Input, requestID string, a adoptDriftArgs) error {
	st, err := store.New(clients.DynamoDB, rcfg.StateTable)
	if err != nil {
		return err
	}
	owner, _, err := r.owner() // its own execution id: the deploy takes the lease again afterwards
	if err != nil {
		return err
	}
	reader := awsapi.LambdaReader(lambdaclient.Lambda(rr.cfg, nil))
	deps := recover.AdoptDeps{
		Store: st, Baseline: baseline.NewS3(clients.S3, rcfg.PackageBucket),
		Observe: func(ctx context.Context, targets []observe.Target) (model.Snapshot, error) {
			return observe.Observe(ctx, reader, in.Alias, targets)
		},
	}
	req := recover.AdoptDriftRequest{
		PK: model.PartitionKey(in.Account, in.Region, in.Service, in.Stage), Service: in.Service, Stage: in.Stage, Alias: in.Alias,
		Actor: a.actor, Reason: a.reason, Owner: owner,
	}
	if requestID != "" {
		req.RequestHash = store.RequestHash(requestID)
	}
	adopt := r.AdoptDrift
	if adopt == nil {
		adopt = recover.AdoptDrift
	}
	res, err := adopt(ctx, deps, req)
	if err != nil {
		return fmt.Errorf("adopting the drift (the deploy did not start): %w", err)
	}
	if res.Adopted {
		log.Infof("adopted what AWS holds as generation %d (operation %s); deploying on top of it", res.Generation, res.OperationID)
	} else {
		log.Infof("--adopt-drift: %s", res.Reason)
	}
	for _, w := range res.Warnings {
		log.Warnf("adopt: %s", w)
	}
	return nil
}

// actorOK validates the actor with the rules of the adopt (a GitHub login).
func actorOK(actor string) bool { return recover.ValidAdoptActor(actor) }

// adoptFailure turns a failed adoption into what the deploy would have produced for the
// same situation: the exit code of G1 (2 for a service blocked by a previous deploy, 5
// for a service another run holds, 1 for anything else) and the result file CI reads
// (C3, Slack), so a refused --adopt-drift is reported like a refused deploy. The deploy
// did not start in any of them.
func (r *Recovery) adoptFailure(err error) error {
	rep := run.Report{SchemaVersion: 1, Result: "FAILED", ExitCode: run.ExitFailed}
	var blocked *recover.AdoptBlockedError
	var busy *recover.AdoptBusyError
	switch {
	case errors.As(err, &blocked):
		rep.Result, rep.Reason, rep.OperationID, rep.ExitCode = string(model.OpBlocked), string(blocked.Reason), blocked.OpID, run.ExitBlocked
	case errors.As(err, &busy):
		rep.Result, rep.OperationID, rep.ExitCode = "BUSY", busy.OpID, run.ExitBusy
	}
	log.Infof("recoverable deploy: result=%s reason=%s operation=%s (--adopt-drift: the deploy did not start)", rep.Result, rep.Reason, rep.OperationID)
	if werr := run.WriteResultFile(r.env(run.EnvResultFile), rep); werr != nil {
		log.Warnf("recoverable deploy: %v", werr) // the exit code still says how it ended
	}
	return &ExitError{Code: rep.ExitCode, Err: err}
}
