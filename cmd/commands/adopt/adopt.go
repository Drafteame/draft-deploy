// Package adopt exposes the `adopt` command: record what is in AWS today as the
// new baseline of a service, signed with who and why.
package adopt

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// options are the flags of the command.
type options struct {
	Service, Stage, Account, Region, Profile string
	Alias, Operation                         string
	Reason                                   string
	Repo                                     string
	RunID                                    int64
	Attempt                                  int
}

// deps are the collaborators of the command. Tests replace newDeps with fakes so
// no AWS or GitHub client is ever created.
type deps struct {
	recoverpkg.AdoptRunDeps
	// PK is the partition of the service (account and region resolved).
	PK string
}

func newCmd() *cobra.Command {
	var o options
	cmd := &cobra.Command{
		Use:   "adopt",
		Short: "Record what is in AWS today as the new baseline",
		Long: `Accept what AWS holds today as the new starting point of a service, and
sign it: who (the actor of the CI run: GITHUB_TRIGGERING_ACTOR, else GITHUB_ACTOR; from
a laptop it can be forged, so adopt is meant for CI), when and why (--reason).

  draft-deploy adopt --service-name igaming --stage prod --reason "alias moved by hand, adopting v42"

--reason is required: without it nothing is read and nothing is written.

adopt reads AWS (it never changes Lambda), waits until every function is stable
and two consecutive observations agree, writes the new baseline (generation + 1;
environment variables are recorded by NAME only, never by value) and closes the
operation ADOPTED, which frees the service. A later rollback goes back to the
adopted state.

  - BLOCKED service (drift, an unknown result...): adopt takes the reservation
    like takeover does (the reservation must have expired and GitHub must say the
    blocked run ended; needs GITHUB_TOKEN) and closes that operation ADOPTED.
  - AVAILABLE service (an emergency change by hand): adopt opens an ADOPT
    operation of its own.
  - BUSY service (a deploy is running): refused. FAILED operations are final and
    have nothing to adopt.

Needs --state-table and --package-bucket (or their environment variables).

Exit codes: 0 adopted, 3 nothing taken because the service is held by another
process or its run is not confirmed ended (retry later), 1 any other error.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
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
	f.StringVar(&o.Alias, "alias", "live", "Live alias of the service's functions")
	f.StringVar(&o.Operation, "operation", "", "Operation to adopt (default: the one that holds the service); a final one is refused")
	f.StringVar(&o.Reason, "reason", "", "Why what is in AWS is adopted (required)")
	f.StringVar(&o.Repo, "repo", "", "GitHub repository owner/name of the run that holds a BLOCKED service (default GITHUB_REPOSITORY)")
	f.Int64Var(&o.RunID, "run-id", 0, "GitHub run id of this process (default GITHUB_RUN_ID)")
	f.IntVar(&o.Attempt, "run-attempt", 0, "GitHub run attempt of this process (default GITHUB_RUN_ATTEMPT)")
	_ = cmd.MarkFlagRequired("service-name")
	return cmd
}

func run(cmd *cobra.Command, o *options) error {
	runpkg.ClearOutcomeFile(os.Getenv) // a stale file of an earlier command must never be read as this one's outcome
	// 1. What needs no AWS is checked first: no reason, no actor, no opt-in, no
	// process identity never reaches a client.
	// Who triggered THIS run (a re-run by someone else is theirs), then who started the
	// workflow. From a laptop with credentials the variable can be set to anything: the
	// signature is trustworthy in CI only.
	reason, actor := strings.TrimSpace(o.Reason), firstNonEmpty(os.Getenv("GITHUB_TRIGGERING_ACTOR"), os.Getenv("GITHUB_ACTOR"))
	if err := recoverpkg.ValidateAdoptReason(o.Reason); err != nil {
		return err
	}
	switch {
	case actor == "":
		return fmt.Errorf("%w: adopt needs who adopts: GITHUB_ACTOR is not set (run it from the CI workflow)", recoverpkg.ErrAdoptInput)
	case !recoverpkg.ValidAdoptActor(actor):
		return fmt.Errorf("%w: the CI actor %q is not a GitHub login", recoverpkg.ErrAdoptInput, actor)
	}
	cfg, err := recovery.Resolve(recovery.Flags, os.Getenv)
	if err != nil {
		return err
	}
	if !cfg.Enabled() {
		return recoverpkg.ErrRecoveryDisabled
	}
	o.Repo = firstNonEmpty(o.Repo, os.Getenv("GITHUB_REPOSITORY"))
	if o.RunID == 0 {
		o.RunID, _ = strconv.ParseInt(os.Getenv("GITHUB_RUN_ID"), 10, 64)
	}
	if o.Attempt == 0 {
		o.Attempt, _ = strconv.Atoi(os.Getenv("GITHUB_RUN_ATTEMPT"))
	}
	if o.RunID < 1 || o.Attempt < 1 {
		return errors.New("adopt needs --run-id and --run-attempt (or GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT): they identify this process")
	}
	owner, err := store.NewOwner(o.RunID, o.Attempt, store.NewExecID())
	if err != nil {
		return err
	}

	// 2. Clients.
	d, err := newDeps(cmd.Context(), cfg, *o)
	if err != nil {
		return err
	}
	res, err := recoverpkg.RunAdopt(cmd.Context(), d.AdoptRunDeps, recoverpkg.AdoptRequest{
		PK: d.PK, Service: o.Service, Stage: o.Stage, Alias: o.Alias, OpID: o.Operation, Actor: actor, Reason: reason,
		Repo: o.Repo, Owner: owner, PollEvery: wait.poll, WaitMax: wait.max,
	})
	if err != nil {
		if busy(err) {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error: %v\n", err)
			exit(ExitNotConfirmed)
		}
		return err
	}
	writeOutcome(o, actor, reason, res)
	out := cmd.OutOrStdout()
	kind := "operation " + res.OperationID
	if res.Free {
		kind = "ADOPT operation " + res.OperationID
	}
	_, _ = fmt.Fprintf(out, "Adopted %s of %s/%s: what AWS holds is now generation %d (%s), %d function(s). The service is free.\n",
		kind, o.Service, o.Stage, res.Generation, res.Baseline.URI, len(res.Functions))
	for _, w := range res.Warnings {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
	}
	return nil
}

// writeOutcome writes outcome.json (DRAFT_DEPLOY_OUTCOME_FILE, or next to DRAFT_DEPLOY_RESULT_FILE) for an adopt that closed: adopted. The actor
// is written as the hash the operation records, never the login. It never changes the exit code.
func writeOutcome(o *options, actor, reason string, res recoverpkg.AdoptResult) {
	fns := make([]outcome.Function, len(res.Functions))
	for i, n := range res.Functions {
		fns[i] = outcome.Function{Name: runpkg.ShortFunction(n, o.Service, o.Stage), Result: outcome.ResultAdopted}
	}
	runpkg.WriteCommandOutcome(os.Getenv, outcome.Adopted, outcome.Facts{
		Service: o.Service, Stage: o.Stage, Operation: res.OperationID, Generation: res.Generation,
		Actor: telemetry.ActorHash(actor).String(), Given: reason,
	}, 0, res.Warnings, fns)
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ExitNotConfirmed is the exit code when nothing was adopted because another
// process holds the service or its run is not confirmed ended: the caller can
// retry. It is the same code as takeover's.
const ExitNotConfirmed = 3

// exit ends the process; tests replace it.
var exit = log.Terminate

func busy(err error) bool {
	return errors.Is(err, recoverpkg.ErrAdoptBusy) || errors.Is(err, recoverpkg.ErrRunStillActive) ||
		errors.Is(err, recoverpkg.ErrCannotConfirm) || errors.Is(err, recoverpkg.ErrLeaseNotExpired) ||
		errors.Is(err, recoverpkg.ErrTakeoverConflict) || errors.Is(err, recoverpkg.ErrTakeoverOwnRun)
}

// wait bounds the wait for a canceled run to end; zero means the defaults of
// recover (tests shorten it).
var wait struct{ poll, max time.Duration }

var adoptCmd = newCmd()

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return adoptCmd
}
