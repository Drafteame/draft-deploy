// Package takeover exposes the `takeover` command: take the lease of a service
// whose previous run stopped, once GitHub confirms that run ended.
package takeover

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	pkgaws "github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// options are the flags of the command.
type options struct {
	Service, Stage, Account, Region, Profile string
	Repo                                     string
	RunID                                    int64
	Attempt                                  int
}

// deps are the collaborators of the command. Tests replace newDeps with fakes
// so no AWS or GitHub client is ever created.
type deps struct {
	Store  recoverpkg.TakeoverStore
	GitHub awsapi.GitHub
	// PK is the partition of the service (account and region resolved).
	PK string
}

var newDeps = func(ctx context.Context, o options) (deps, error) {
	// takeover only uses DynamoDB and GitHub, never S3: it asks for the state
	// table alone (recovery.Resolve would also demand the package bucket).
	table := firstNonEmpty(recovery.Flags.StateTable, os.Getenv(recovery.EnvStateTable))
	if table == "" {
		return deps{}, errors.New("takeover needs --state-table (or DRAFT_DEPLOY_STATE_TABLE)")
	}
	awscfg, err := pkgaws.LoadConfig(ctx, o.Profile)
	if err != nil {
		return deps{}, err
	}
	account, region := o.Account, o.Region
	if account == "" {
		if account, err = pkgaws.GetAccountID(ctx, awscfg); err != nil {
			return deps{}, fmt.Errorf("resolving account: %w", err)
		}
	}
	if region == "" {
		region = awscfg.Region
	}
	ddb, err := recovery.NewClientFactory(awscfg).NewDynamoDB(ctx)
	if err != nil {
		return deps{}, err
	}
	st, err := store.New(ddb, table)
	if err != nil {
		return deps{}, err
	}
	token := firstNonEmpty(os.Getenv("GITHUB_TOKEN"), os.Getenv("GH_TOKEN"))
	if token == "" {
		return deps{}, errors.New("takeover needs a GitHub token in GITHUB_TOKEN (actions: write) to ask about the previous run")
	}
	return deps{
		Store:  st,
		GitHub: &recoverpkg.GitHubREST{Token: token, BaseURL: firstNonEmpty(os.Getenv("GITHUB_API_URL"), recoverpkg.DefaultGitHubAPI)},
		PK:     model.PartitionKey(account, region, o.Service, o.Stage),
	}, nil
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func newCmd() *cobra.Command {
	var o options
	cmd := &cobra.Command{
		Use:   "takeover",
		Short: "Confirm the previous job ended and take over the lease",
		Long: `Take over a service whose previous run stopped (the reservation expired).

  draft-deploy takeover --service-name igaming --stage prod

takeover asks GitHub about the run that holds the reservation (leaseRunId). It
only takes over when GitHub says that run ended; if it is still running it asks
GitHub to cancel it and waits. If GitHub does not answer, or the reservation has
not expired yet, it takes nothing and the service stays as it was. The takeover
is recorded as a TAKEOVER step (who lost the reservation, which run was
confirmed) and the reservation turn (leaseEpoch) goes up, so the old process
cannot write any more.

It does not touch AWS. The new reservation lasts 5 minutes and is not renewed by
this command: resume and rollback take over by themselves, in the same process
that then continues the work.

This process is identified by --run-id and --run-attempt (default
GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT). It needs --state-table (or
DRAFT_DEPLOY_STATE_TABLE) and GITHUB_TOKEN; it does not use the package bucket.

Exit codes: 0 taken over, 3 nothing taken because the previous run is not
confirmed ended (still running, not confirmed, reservation not expired, lost a
race): retry later; 1 any other error.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: false,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, &o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.Service, "service-name", "", "Service name")
	f.StringVar(&o.Stage, "stage", "dev", "Deployment stage")
	f.StringVar(&o.Account, "account", "", "AWS account id (default: the one of the credentials)")
	f.StringVar(&o.Region, "region", "", "AWS region (default: the one of the credentials)")
	f.StringVar(&o.Profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	f.StringVar(&o.Repo, "repo", "", "GitHub repository owner/name of the run that holds the reservation (default GITHUB_REPOSITORY)")
	f.Int64Var(&o.RunID, "run-id", 0, "GitHub run id of this process (default GITHUB_RUN_ID)")
	f.IntVar(&o.Attempt, "run-attempt", 0, "GitHub run attempt of this process (default GITHUB_RUN_ATTEMPT)")
	_ = cmd.MarkFlagRequired("service-name")
	return cmd
}

func run(cmd *cobra.Command, o *options) error {
	runpkg.ClearOutcomeFile(os.Getenv) // a stale file of an earlier command must never be read as this one's outcome
	o.Repo = firstNonEmpty(o.Repo, os.Getenv("GITHUB_REPOSITORY"))
	if o.RunID == 0 {
		o.RunID, _ = strconv.ParseInt(os.Getenv("GITHUB_RUN_ID"), 10, 64)
	}
	if o.Attempt == 0 {
		o.Attempt, _ = strconv.Atoi(os.Getenv("GITHUB_RUN_ATTEMPT"))
	}
	if o.Repo == "" || o.RunID < 1 || o.Attempt < 1 {
		return errors.New("takeover needs --repo, --run-id and --run-attempt (or GITHUB_REPOSITORY, GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT): they identify this process")
	}
	owner, err := store.NewOwner(o.RunID, o.Attempt, store.NewExecID())
	if err != nil {
		return err
	}
	d, err := newDeps(cmd.Context(), *o)
	if err != nil {
		return err
	}
	res, err := recoverpkg.RunTakeover(cmd.Context(), d.Store, d.GitHub,
		recoverpkg.TakeoverInput{PK: d.PK, Repo: o.Repo, Owner: owner, PollEvery: wait.poll, WaitMax: wait.max},
		telemetry.RunInfo{Service: o.Service, Stage: o.Stage})
	if err != nil {
		if busy(err) {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error: %v\n", err)
			exit(ExitNotConfirmed)
		}
		return err
	}
	// takeover does not read AWS, so there is no per-function state to tell: the operation is open and `status` says where it stands.
	runpkg.WriteCommandOutcome(os.Getenv, outcome.TookOver, outcome.Facts{Service: o.Service, Stage: o.Stage, Operation: res.OpID}, 0, nil, nil)
	out := cmd.OutOrStdout()
	if res.Replayed {
		_, _ = fmt.Fprintf(out, "Already taken over by this process (turn %d). Nothing written.\n", res.Lease.Epoch)
		return nil
	}
	_, _ = fmt.Fprintf(out, "Took over %s of %s: run %s ended", o.Service, o.Stage, res.PreviousRunID)
	if res.Canceled {
		_, _ = fmt.Fprint(out, " (canceled by takeover)")
	}
	_, _ = fmt.Fprintf(out, ".\nOperation %s, reservation turn %d, step %d recorded. The reservation lasts 5 minutes and this command does not renew it.\n",
		res.OpID, res.Lease.Epoch, res.StepSeq)
	// Next step: the takeover is not needed before resume or rollback (they take the reservation themselves), and its own
	// reservation blocks both until it expires.
	_, _ = fmt.Fprintf(out, "Next: once the reservation has expired (5 minutes), finish the operation with `draft-deploy resume --service-name %s --stage %s` or go back with `draft-deploy rollback --service-name %s --stage %s`. Both take the reservation themselves, so a takeover is only needed to stop the old run from writing.\n",
		o.Service, o.Stage, o.Service, o.Stage)
	return nil
}

// ExitNotConfirmed is the exit code when nothing was taken because the previous
// run is not confirmed ended (or the lease is alive, or a race was lost): the
// caller can retry. Other errors exit 1 (through main). A single exit-code
// table for all commands would belong to main and the contracts; until then it
// is local to this command.
const ExitNotConfirmed = 3

// exit ends the process; tests replace it.
var exit = log.Terminate

func busy(err error) bool {
	return errors.Is(err, recoverpkg.ErrRunStillActive) || errors.Is(err, recoverpkg.ErrCannotConfirm) ||
		errors.Is(err, recoverpkg.ErrLeaseNotExpired) || errors.Is(err, recoverpkg.ErrTakeoverConflict) ||
		errors.Is(err, recoverpkg.ErrTakeoverOwnRun)
}

// wait bounds the wait for a canceled run to end; zero means the defaults of
// recover (tests shorten it).
var wait struct{ poll, max time.Duration }

var takeoverCmd = newCmd()

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return takeoverCmd
}
