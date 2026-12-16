// Package rollback exposes the `rollback` command (R4): take the turn of a blocked
// or stopped deploy and send the service back to its last good state.
package rollback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/actions/deploy"
	pkgaws "github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
)

// Exit codes: the table of G1 (run.ExitOK ... run.ExitBusy), so CI reads one set of numbers
// for deploy, resume and rollback. They are duplicated here because the command cannot decide
// them from recover (which cannot import run: a cycle); TestExitCodesMatchRun pins the parity.
// 0 is ROLLED_BACK. 3 (run.ExitNotDeployed) is NOT used: it means "this package is not live"
// for a deploy and a CI that read it as "rolled back" would confuse a busy service with a
// success. takeover's own 3 ("not confirmed") never reaches here: it is reported as busy (5).
const (
	// ExitFailed: any other error; nothing was left half done that a person must decide.
	ExitFailed = 1
	// ExitBlocked: the rollback went as far as it could and the service is BLOCKED
	// again with a reason.
	ExitBlocked = 2
	// ExitInProgress: the lease was lost before the block could be written; the
	// operation is still open and takeover or resume decides.
	ExitInProgress = 4
	// ExitRollbackUnhealthy: the rollback CLOSED (ROLLED_BACK, every alias back on its previous
	// version) but at least one restored function failed its informative healthcheck; nothing
	// was moved again and the report names the functions. G1's table has no 6: it is this
	// command's own and the alignment is a request (G1 should reserve it).
	ExitRollbackUnhealthy = 6
	// ExitBusy: another process holds the service (or its run is not confirmed ended):
	// nothing was changed, retry later.
	ExitBusy = 5
)

// options are the flags of the command.
type options struct {
	Service, Stage, Account, Region, Profile string
	ServiceDir                               string
	Repo                                     string
	RunID                                    int64
	Attempt                                  int
	Alias                                    string
	AcceptIrreversible                       bool
	SkipHealthcheck                          bool
}

// deps are the collaborators of the command. Tests replace newDeps with fakes so
// no AWS or GitHub client is ever created.
type deps struct {
	recoverpkg.RollbackDeps
	Account, Region string
}

var newDeps = func(ctx context.Context, o options) (deps, error) {
	cfg, err := recovery.Resolve(recovery.Flags, os.Getenv)
	if err != nil {
		return deps{}, err
	}
	if !cfg.Enabled() {
		return deps{}, errors.New("rollback needs --state-table and --package-bucket (or DRAFT_DEPLOY_STATE_TABLE and DRAFT_DEPLOY_PACKAGE_BUCKET): the baseline it goes back to lives in the bucket")
	}
	token := firstNonEmpty(os.Getenv("GITHUB_TOKEN"), os.Getenv("GH_TOKEN"))
	if token == "" {
		return deps{}, errors.New("rollback needs a GitHub token in GITHUB_TOKEN (actions: write) to ask about the previous run")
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
	clients, err := recovery.Activate(ctx, cfg, recovery.NewClientFactory(awscfg))
	if err != nil {
		return deps{}, err
	}
	st, err := store.New(clients.DynamoDB, cfg.StateTable)
	if err != nil {
		return deps{}, err
	}
	return deps{
		RollbackDeps: recoverpkg.RollbackDeps{
			Store: st, Baseline: baseline.NewS3(clients.S3, cfg.PackageBucket),
			GitHub:  &recoverpkg.GitHubREST{Token: token, BaseURL: firstNonEmpty(os.Getenv("GITHUB_API_URL"), recoverpkg.DefaultGitHubAPI)},
			Clients: productionClients(awscfg, account),
		},
		Account: account, Region: region,
	}, nil
}

// productionClients are the AWS clients of the steps, all from awsclient: ONE Lambda client through
// the process Limiter, reads retried (12 attempts, Retry-After), writes with one attempt (the engine
// and the step packages own them and read AWS before they declare "not applied"). Every client
// comes from the same aws.Config (shared HTTP client and tracing).
func productionClients(cfg awssdk.Config, account string) recoverpkg.RollbackClients {
	lam := lambdaclient.Lambda(cfg, nil)
	api := httpapisteps.NewClient(cfg, account)
	return recoverpkg.RollbackClients{
		Lambda: lam, Reader: lam, Invoker: lam, Metrics: awsclient.CloudWatch(cfg),
		Aliases: lam, Lifecycle: lam, Triggers: lam, API: api, APIPerms: api,
	}
}

// ProductionClients is the set of AWS clients of the steps of a rollback, for the commands that
// reuse its restore path (`revert`): one Lambda client through the process Limiter, reads retried
// and writes with one attempt, every client from the same aws.Config.
func ProductionClients(cfg awssdk.Config, account string) recoverpkg.RollbackClients {
	return productionClients(cfg, account)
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
		Use:   "rollback",
		Short: "Return to the previous versions and verify",
		Long: `Take the turn of a blocked or stopped deploy and send the service back to its
last good state (the baseline of the generation the deploy started from).

  draft-deploy rollback --service-name igaming --stage prod

Comes back: the alias of every function that moved (each one validated), the
provisioned concurrency, asynchronous invocation and tags the deploy touched, and
the stage of the HTTP API. The functions the deploy created are deleted. Reserved
concurrency stays at the larger of the previous and the new value: a rollback
never leaves less capacity.

The event source mappings the deploy changed get their batch size, batching window,
response types and maximum concurrency back, when the ledger recorded them. The
mappings the deploy created are disabled, not deleted.

Does not come back: the IAM permissions the deploy added, a trigger's filter,
EventBridge rules and their targets, $LATEST (it may keep the failed code; it gets
no traffic), and a function the deploy deleted. If the deploy deleted functions rollback refuses
until you say you know it: --accept-irreversible.

If the rollback is cut half way, run it again: it takes the turn, resolves what
was left pending and finishes. A deploy that ended FAILED (no traffic was
changed) has nothing to roll back.

It takes the turn through takeover: the reservation of the previous process must
have expired and GitHub must say its run ended. This process is identified by
--run-id and --run-attempt (default GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT).

The aliases go straight back to the previous version at 100%: no gradual shift, no
wait, no metrics window. Once ALL of them are back, each restored function is
invoked once with its configured healthcheck. That check is only informative: if
it fails nothing is moved again, the operation still closes ROLLED_BACK, the report
names the functions and the exit code is 6. A function with no configured
healthcheck is restored and reported. --skip-healthcheck turns it off (emergencies).

The healthcheck of each function is the one deploy computes: rollback reads the
service like deploy does (--service-dir, or --service-name searched from the git
root; service.pkl for --stage) and uses the same calculation. If the service
cannot be read it goes on, says why, and reports every function as having no
healthcheck.

Needs --state-table and --package-bucket (or their environment variables) and
GITHUB_TOKEN.

Exit codes (those of a recoverable deploy, plus 6): 0 rolled back, 2 blocked again
(see the reason), 4 the lease was lost and the operation is still open (takeover or
resume decides), 5 the service is busy (retry later), 6 rolled back but a restored
function failed its healthcheck, 1 any other error.`,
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
	f.StringVar(&o.ServiceDir, "service-dir", "", "Path to the service directory with service.pkl, for its healthchecks (default: searched by --service-name from the git root, as deploy does)")
	f.StringVar(&o.Account, "account", "", "AWS account id (default: the one of the credentials)")
	f.StringVar(&o.Region, "region", "", "AWS region (default: the one of the credentials)")
	f.StringVar(&o.Profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	f.StringVar(&o.Repo, "repo", "", "GitHub repository owner/name of the run that holds the reservation (default GITHUB_REPOSITORY)")
	f.Int64Var(&o.RunID, "run-id", 0, "GitHub run id of this process (default GITHUB_RUN_ID)")
	f.IntVar(&o.Attempt, "run-attempt", 0, "GitHub run attempt of this process (default GITHUB_RUN_ATTEMPT)")
	f.StringVar(&o.Alias, "alias", "live", "Production alias of the functions")
	f.BoolVar(&o.AcceptIrreversible, "accept-irreversible", false, "Go on although the deploy deleted functions (they cannot come back)")
	f.BoolVar(&o.SkipHealthcheck, "skip-healthcheck", false, "Emergencies: do not invoke the restored functions (the healthcheck is on by default and only informative)")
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
		return errors.New("rollback needs --repo, --run-id and --run-attempt (or GITHUB_REPOSITORY, GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT): they identify this process")
	}
	owner, err := store.NewOwner(o.RunID, o.Attempt, store.NewExecID())
	if err != nil {
		return err
	}
	d, err := newDeps(cmd.Context(), *o)
	if err != nil {
		return err
	}
	d.PollEvery, d.WaitMax = wait.poll, wait.max
	var health map[string]alias.Health
	if !o.SkipHealthcheck { // an emergency never waits for the service config
		var problems []string
		health, problems = loadHealth(cmd.Context(), *o, d.Account, d.Region)
		for _, p := range problems {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: healthcheck source: %s\n", p)
		}
	}
	res, err := rollbackFn(cmd.Context(), d.RollbackDeps, recoverpkg.RollbackInput{
		Service: o.Service, Stage: o.Stage, Account: d.Account, Region: d.Region, Repo: o.Repo, Owner: owner, Alias: o.Alias,
		FunctionHealth: health, SkipHealthcheck: o.SkipHealthcheck, AcceptIrreversible: o.AcceptIrreversible,
		Actor: runpkg.DeployActor(os.Getenv),
	})
	report(cmd.OutOrStdout(), o, res)
	writeOutcome(o, res, err)
	if code := exitCodeFor(err); code != 0 && code != ExitFailed {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error: %v\n", err)
		exit(code)
	}
	return err
}

// exitCodeFor maps the error of Rollback to the exit code: 5 when the service is busy
// (nothing changed, retry later), 2 when the rollback blocked the service again, 4 when the
// lease was lost and nothing could be recorded, 1 for any other error and 0 for none.
func exitCodeFor(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, recoverpkg.ErrRollbackBusy):
		return ExitBusy
	case errors.Is(err, recoverpkg.ErrRollbackBlocked):
		return ExitBlocked
	case errors.Is(err, recoverpkg.ErrRollbackUnhealthy):
		return ExitRollbackUnhealthy
	case errors.Is(err, store.ErrLeaseLost), errors.Is(err, recoverpkg.ErrRollbackLease):
		return ExitInProgress
	}
	return ExitFailed
}

// report says what the rollback did. It prints function names, step numbers and
// reasons from the closed set; never a value of the environment or a secret.
func report(out io.Writer, o *options, res recoverpkg.RollbackResult) {
	if res.OpID == "" {
		return
	}
	switch {
	case res.Status == model.OpRolledBack:
		_, _ = fmt.Fprintf(out, "Rolled back %s/%s: operation %s is ROLLED_BACK (generation %d).\n", o.Service, o.Stage, res.OpID, res.ClosedGeneration)
	case res.BlockReason != "":
		_, _ = fmt.Fprintf(out, "The rollback of %s/%s stopped: operation %s is BLOCKED (%s, step %d).\n", o.Service, o.Stage, res.OpID, res.BlockReason, res.BlockStep)
	}
	if res.Resumed {
		_, _ = fmt.Fprintln(out, "It finished a rollback that had been cut.")
	}
	if len(res.Restored) > 0 {
		_, _ = fmt.Fprintf(out, "Aliases back on their previous version: %s\n", strings.Join(res.Restored, ", "))
	}
	for _, u := range res.Unhealthy {
		_, _ = fmt.Fprintf(out, "Healthcheck FAILED after the rollback: %s\n", u)
	}
	if len(res.Deleted) > 0 {
		_, _ = fmt.Fprintf(out, "Functions created by the deploy, deleted: %s\n", strings.Join(res.Deleted, ", "))
	}
	for _, w := range res.Warnings {
		_, _ = fmt.Fprintf(out, "Warning: %s\n", w)
	}
}

// writeOutcome writes outcome.json (DRAFT_DEPLOY_OUTCOME_FILE, or next to DRAFT_DEPLOY_RESULT_FILE) when the rollback closed: rolled_back.by_command,
// or rolled_back.unhealthy (exit 6) when a restored function failed its healthcheck. The other ends write none. It never changes the exit code.
func writeOutcome(o *options, res recoverpkg.RollbackResult, err error) {
	if res.Status != model.OpRolledBack || (err != nil && !errors.Is(err, recoverpkg.ErrRollbackUnhealthy)) {
		return
	}
	short := func(names []string) []string {
		out := make([]string, len(names))
		for i, n := range names {
			out[i] = runpkg.ShortFunction(n, o.Service, o.Stage)
		}
		return out
	}
	f := outcome.Facts{Service: o.Service, Stage: o.Stage, Operation: res.OpID, Generation: res.ClosedGeneration}
	var fns []outcome.Function
	for _, n := range short(res.Restored) {
		fns = append(fns, outcome.Function{Name: n, Result: "ROLLED_BACK"})
	}
	id := outcome.RolledBackByCommand
	var notes []string
	if len(res.Restored) > 0 {
		notes = append(notes, "Aliases back on their previous version: "+strings.Join(short(res.Restored), ", ")+".")
	}
	if len(res.Deleted) > 0 {
		notes = append(notes, "Functions created by the deploy, deleted: "+strings.Join(short(res.Deleted), ", ")+".")
	}
	exit := 0
	if err != nil {
		id, exit = outcome.RolledBackUnhealthy, ExitRollbackUnhealthy
		notes = append(notes, "Failed the healthcheck: "+strings.Join(short(res.Unhealthy), "; ")+".")
	}
	f.Detail = strings.Join(notes, " ")
	runpkg.WriteCommandOutcome(os.Getenv, id, f, exit, res.Warnings, fns)
}

// loadHealth reads the service the way deploy does (the service directory by --service-dir or
// by name from the git root, service.pkl evaluated for the stage) and computes the healthcheck of
// each function with the deploy's own calculation (deploy.ServiceHealth). A service that cannot be
// read is not an error: the rollback goes on and every function is reported as having no
// healthcheck configured; the problems are printed.
var loadHealth = func(ctx context.Context, o options, account, region string) (map[string]alias.Health, []string) {
	dir, err := deploy.ResolveService(o.ServiceDir, o.Service)
	if err != nil {
		return nil, []string{err.Error()}
	}
	cfg, err := deploy.LoadServiceConfig(ctx, dir, o.Stage, account, region)
	if err != nil {
		return nil, []string{err.Error()}
	}
	return deploy.ServiceHealth(dir, cfg)
}

// rollbackFn is recover.Rollback; tests replace it.
var rollbackFn = recoverpkg.Rollback

// exit ends the process; tests replace it.
var exit = log.Terminate

// wait bounds takeover's wait for a canceled run to end; zero means the defaults
// (tests shorten it).
var wait struct {
	poll, max time.Duration
}

var rollbackCmd = newCmd()

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return rollbackCmd
}
