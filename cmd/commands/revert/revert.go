// Package revert exposes the `revert` command (DEV-943): move the live alias of a service, or of one
// function, back to the versions of an earlier generation. It is the way back from a release that
// finished and passed its checks, which `rollback` cannot undo.
package revert

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/cmd/commands/rollback"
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
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Exit codes: the table of `rollback` (and of G1: run.ExitOK ... run.ExitBusy), so CI reads one set of
// numbers for deploy, resume, rollback and revert. They are the rollback package's own constants;
// TestExitCodesAreThoseOfRollbackAndRun pins the parity. 0 is "reverted" (warnings included).
const (
	// ExitFailed: any other error, or a preflight that refused: nothing was left half done.
	ExitFailed = rollback.ExitFailed
	// ExitBlocked: the service is BLOCKED (by another operation, or by this revert after it went as
	// far as it could).
	ExitBlocked = rollback.ExitBlocked
	// ExitInProgress: the lease was lost and the operation is still open: run `revert` again.
	ExitInProgress = rollback.ExitInProgress
	// ExitBusy: another process holds the service: nothing was changed, retry later.
	ExitBusy = rollback.ExitBusy
	// ExitRevertUnhealthy: the revert CLOSED (every alias is on its target version) but a function
	// failed its informative healthcheck; nothing was moved again.
	ExitRevertUnhealthy = rollback.ExitRollbackUnhealthy
)

// options are the flags of the command.
type options struct {
	Service, Stage, Account, Region, Profile string
	ServiceDir                               string
	Repo                                     string
	RunID                                    int64
	Attempt                                  int
	Alias                                    string
	Function                                 string
	ToGeneration                             int64
	ToSHA                                    string
	SkipHealthcheck                          bool
}

// deps are the collaborators of the command. Tests replace newDeps with fakes so no AWS or GitHub
// client is ever created.
type deps struct {
	recoverpkg.RevertDeps
	Account, Region string
}

var newDeps = func(ctx context.Context, o options) (deps, error) {
	cfg, err := recovery.Resolve(recovery.Flags, os.Getenv)
	if err != nil {
		return deps{}, err
	}
	if !cfg.Enabled() {
		return deps{}, errors.New("revert needs --state-table and --package-bucket (or DRAFT_DEPLOY_STATE_TABLE and DRAFT_DEPLOY_PACKAGE_BUCKET): the baselines it goes back to live in the bucket")
	}
	token := firstNonEmpty(os.Getenv("GITHUB_TOKEN"), os.Getenv("GH_TOKEN"))
	if token == "" {
		return deps{}, errors.New("revert needs a GitHub token in GITHUB_TOKEN (actions: write) to ask about the run of an interrupted revert")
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
		RevertDeps: recoverpkg.RevertDeps{RollbackDeps: recoverpkg.RollbackDeps{
			Store: st, Baseline: baseline.NewS3(clients.S3, cfg.PackageBucket),
			GitHub:  &recoverpkg.GitHubREST{Token: token, BaseURL: firstNonEmpty(os.Getenv("GITHUB_API_URL"), recoverpkg.DefaultGitHubAPI)},
			Clients: rollback.ProductionClients(awscfg, account),
		}},
		Account: account, Region: region,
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
		Use:   "revert",
		Short: "Move the aliases back to the versions of an earlier generation",
		Long: `Go back to an earlier generation of a service, or of one function, after a release
that finished and passed its checks turns out to be broken. No build, no publish: the
version you go back to is already in Lambda and already carried its code and environment.

  draft-deploy revert --service-name igaming --stage prod
  draft-deploy revert --service-name igaming --stage prod --function payments
  draft-deploy revert --service-name igaming --stage prod --to-generation 7
  draft-deploy revert --service-name igaming --stage prod --to-sha 1b2c...40 hex...

Target: --to-generation N, or --to-sha <commit> (the full commit: the generation its closed,
successful deploy left the service at; none or several is an error that says what was found),
or, with neither, the generation before the current one. A revert is itself a new
generation, so when the current generation was closed by a revert, revert without a target
REFUSES (nothing written, exit 1): the generation before it is the broken release and it would
bring it back. The message names the generation to pass with --to-generation.

What it does: it takes the lease as a new operation (the service must be free: busy is exit
5, blocked by another operation is exit 2), reads the baseline of the target generation, and
checks, changing nothing, that every target version still exists in Lambda (the prune step
keeps only the most recent ones) with the code hash the baseline recorded. If one does not,
nothing is touched, the operation ends FAILED and the error names the function and the
version. Then each alias goes straight to its target version at 100%: no gradual shift, no
wait, no metrics window (the version served traffic before). Once an alias is back, the
function is invoked once with its configured healthcheck; that check is only informative:
if it fails nothing is moved again and the exit code is 6. --skip-healthcheck turns it off
(emergencies). The healthcheck is the one deploy computes (--service-dir, or --service-name
searched from the git root). The operation closes as a NEW generation whose baseline is what
AWS holds after the move, so the next deploy sees no drift. With --function only that
function moves and the rest of the baseline is carried over untouched.

WHAT REVERT DOES NOT REVERT (read it before you rely on it):
  - the IAM permissions of the broken release (they stay);
  - its triggers: event source mappings, filters and batch sizes;
  - its HTTP API: routes, integrations and stage;
  - configuration that lives outside the version: reserved and provisioned concurrency,
    asynchronous invocation, tags;
  - data or schema changes (a migration, events already processed);
  - functions created after the target generation (they are not touched and keep the new code).
The command compares what it can and warns with the concrete differences. The baseline does
not record triggers, the HTTP API or IAM, so for those it reads the ledger: it warns only when
the desired configuration CHANGED between the target generation and the current one (it names
the first generation that did); a deploy that applied the same values says nothing. A Note
appears only when the ledger cannot answer. Warnings do not change the exit code.

If the revert is cut half way (process killed, lease expired), run the same command again from
another run: it takes the lease over (the old one must have expired and GitHub must say its run
ended), continues the target it recorded (a different target is refused), resolves what the cut
left pending, moves no alias twice and closes. This process is identified by --run-id and
--run-attempt (default GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT).

It writes the result file named by DRAFT_DEPLOY_RESULT_FILE, as deploy does (result, operationId,
closedGeneration, plus fromGeneration, toGeneration and revertedFunctions), for every outcome.

Needs --state-table and --package-bucket (or their environment variables) and GITHUB_TOKEN.
The baseline of a generation is found from the operation that closed it, which records its
key and hash; only generations closed by an older version of draft-deploy are found by
listing the bucket, and for those the AWS role needs s3:ListBucket on baselines/*.

Exit codes (those of rollback): 0 reverted, 1 any other error (a refused preflight included),
2 the service is blocked (see the reason), 4 the lease was lost and the operation is still open
(run it again), 5 the service is busy (retry later), 6 reverted but a function failed its
healthcheck.`,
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
	f.StringVar(&o.Function, "function", "", "Revert one function by key (omit to revert the whole service)")
	f.Int64Var(&o.ToGeneration, "to-generation", 0, "Generation to go back to (default: the one before the current generation)")
	f.StringVar(&o.ToSHA, "to-sha", "", "Full commit whose closed, successful deploy decides the generation to go back to")
	f.StringVar(&o.ServiceDir, "service-dir", "", "Path to the service directory with service.pkl, for its healthchecks (default: searched by --service-name from the git root, as deploy does)")
	f.StringVar(&o.Account, "account", "", "AWS account id (default: the one of the credentials)")
	f.StringVar(&o.Region, "region", "", "AWS region (default: the one of the credentials)")
	f.StringVar(&o.Profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	f.StringVar(&o.Repo, "repo", "", "GitHub repository owner/name of the run that holds the reservation (default GITHUB_REPOSITORY)")
	f.Int64Var(&o.RunID, "run-id", 0, "GitHub run id of this process (default GITHUB_RUN_ID)")
	f.IntVar(&o.Attempt, "run-attempt", 0, "GitHub run attempt of this process (default GITHUB_RUN_ATTEMPT)")
	f.StringVar(&o.Alias, "alias", "live", "Production alias of the functions")
	f.BoolVar(&o.SkipHealthcheck, "skip-healthcheck", false, "Emergencies: do not invoke the functions after the move (the healthcheck is on by default and only informative)")
	_ = cmd.MarkFlagRequired("service-name")
	cmd.MarkFlagsMutuallyExclusive("to-generation", "to-sha")
	return cmd
}

func run(cmd *cobra.Command, o *options) error {
	runpkg.ClearOutcomeFile(os.Getenv) // a stale file of an earlier command must never be read as this one's outcome
	resultFile := os.Getenv(runpkg.EnvResultFile)
	if resultFile != "" { // a stale file of an earlier command must never be read as this one's result
		_ = os.Remove(resultFile)
	}
	o.Repo = firstNonEmpty(o.Repo, os.Getenv("GITHUB_REPOSITORY"))
	if o.RunID == 0 {
		o.RunID, _ = strconv.ParseInt(os.Getenv("GITHUB_RUN_ID"), 10, 64)
	}
	if o.Attempt == 0 {
		o.Attempt, _ = strconv.Atoi(os.Getenv("GITHUB_RUN_ATTEMPT"))
	}
	if o.Repo == "" || o.RunID < 1 || o.Attempt < 1 {
		return errors.New("revert needs --repo, --run-id and --run-attempt (or GITHUB_REPOSITORY, GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT): they identify this process")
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
	res, err := revertFn(cmd.Context(), d.RevertDeps, recoverpkg.RevertInput{
		Service: o.Service, Stage: o.Stage, Account: d.Account, Region: d.Region, Repo: o.Repo, Owner: owner, Alias: o.Alias,
		Function: o.Function, ToGeneration: o.ToGeneration, ToSHA: o.ToSHA, FunctionHealth: health, SkipHealthcheck: o.SkipHealthcheck,
		Actor: runpkg.DeployActor(os.Getenv),
	})
	report(cmd.OutOrStdout(), o, res)
	rep := reportOf(res, err)
	if werr := runpkg.WriteResultFile(resultFile, rep); werr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %v\n", werr) // the exit code still says how it ended
	}
	writeOutcome(o, res, err)
	if code := exitCodeFor(err); code != 0 && code != ExitFailed {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error: %v\n", err)
		exit(code)
	}
	return err
}

// writeOutcome writes outcome.json (DRAFT_DEPLOY_OUTCOME_FILE, or next to DRAFT_DEPLOY_RESULT_FILE) when the revert closed: reverted, or
// rolled_back.unhealthy (exit 6) when a function failed its healthcheck after the move. The other ends write none. It never changes the exit code.
func writeOutcome(o *options, res recoverpkg.RevertResult, err error) {
	if res.Status != model.OpSucceeded || (err != nil && !errors.Is(err, recoverpkg.ErrRevertUnhealthy)) {
		return
	}
	names := append(append([]string{}, res.Moved...), res.AlreadyThere...)
	slices.Sort(names)
	short := func(ns []string) []string {
		out := make([]string, len(ns))
		for i, n := range ns {
			out[i] = runpkg.ShortFunction(n, o.Service, o.Stage)
		}
		return out
	}
	var fns []outcome.Function
	for _, n := range short(names) {
		fns = append(fns, outcome.Function{Name: n, Result: outcome.ResultReverted})
	}
	f := outcome.Facts{Service: o.Service, Stage: o.Stage, Operation: res.OpID, Generation: res.ToGeneration}
	var notes []string
	if len(res.Moved) > 0 {
		notes = append(notes, "Aliases moved to their target version: "+strings.Join(short(res.Moved), ", ")+".")
	}
	id, exit := outcome.Reverted, 0
	if err != nil {
		id, exit = outcome.RolledBackUnhealthy, ExitRevertUnhealthy
		notes = append(notes, "Failed the healthcheck: "+strings.Join(short(res.Unhealthy), "; ")+".")
	}
	f.Detail = strings.Join(notes, " ")
	runpkg.WriteCommandOutcome(os.Getenv, id, f, exit, res.Warnings, fns)
}

// exitCodeFor maps the error of Revert to the exit code: 5 when the service is busy (nothing changed,
// retry later), 2 when the service is blocked, 4 when the lease was lost and the operation is still
// open, 6 when it closed but a function failed its healthcheck, 1 for any other error (a refused
// preflight included) and 0 for none.
func exitCodeFor(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, recoverpkg.ErrRevertBusy):
		return ExitBusy
	case errors.Is(err, recoverpkg.ErrRevertBlocked):
		return ExitBlocked
	case errors.Is(err, recoverpkg.ErrRevertUnhealthy):
		return ExitRevertUnhealthy
	case errors.Is(err, store.ErrLeaseLost), errors.Is(err, recoverpkg.ErrRollbackLease):
		return ExitInProgress
	}
	return ExitFailed
}

// reportOf is the result file of the command (the schema of deploy's, run.Report, written by the same writer): CI reads
// it to tell how the revert ended, so it is built for every outcome.
//
//	SUCCEEDED  closed, new generation (also when a healthcheck failed: the exit code is 6, the revert stands)
//	FAILED     refused before moving anything (failReason PREFLIGHT_REFUSED) or any other error with no operation to blame
//	BLOCKED    the service is blocked (reason, and the operation that blocks it)
//	BUSY       another process holds the service; IN_PROGRESS: the lease was lost and the operation is still open
func reportOf(res recoverpkg.RevertResult, err error) runpkg.Report {
	rep := runpkg.Report{
		OperationID: res.OpID, ClosedGeneration: res.ClosedGeneration, FromGeneration: res.FromGeneration, ToGeneration: res.ToGeneration,
		Warnings: res.Warnings, ExitCode: exitCodeFor(err),
	}
	rep.RevertedFunctions = append(append([]string{}, res.Moved...), res.AlreadyThere...)
	slices.Sort(rep.RevertedFunctions)
	var refused *recoverpkg.RevertRefusedError
	var blocked *recoverpkg.RevertBlockedError
	switch {
	case res.Status == model.OpSucceeded:
		rep.Result = string(model.OpSucceeded)
	case errors.As(err, &refused):
		rep.Result, rep.FailReason, rep.RevertedFunctions = string(model.OpFailed), string(model.FailPreflightRefused), nil
	case errors.As(err, &blocked):
		rep.Result, rep.Reason, rep.FailedStep, rep.OperationID = "BLOCKED", string(blocked.Reason), blocked.Step, firstNonEmpty(res.OpID, blocked.OpID)
	case errors.Is(err, recoverpkg.ErrRevertBusy):
		rep.Result = "BUSY"
	case rep.ExitCode == ExitInProgress:
		rep.Result = "IN_PROGRESS"
	default:
		rep.Result = string(model.OpFailed)
	}
	if rep.Result != string(model.OpSucceeded) {
		rep.ClosedGeneration = 0
	}
	return rep
}

// report says what the revert did. It prints function names, generations, step numbers and reasons from
// the closed set; never a value of the environment or a secret.
func report(out io.Writer, o *options, res recoverpkg.RevertResult) {
	if res.OpID == "" {
		return
	}
	switch {
	case res.Status == model.OpSucceeded:
		_, _ = fmt.Fprintf(out, "Reverted %s/%s to generation %d: operation %s is SUCCEEDED (new generation %d).\n", o.Service, o.Stage, res.ToGeneration, res.OpID, res.ClosedGeneration)
	case res.BlockReason != "":
		_, _ = fmt.Fprintf(out, "The revert of %s/%s stopped: operation %s is BLOCKED (%s, step %d). Run it again once the cause is fixed, or use adopt.\n", o.Service, o.Stage, res.OpID, res.BlockReason, res.BlockStep)
	case len(res.Refused) > 0:
		_, _ = fmt.Fprintf(out, "The revert of %s/%s to generation %d was REFUSED before moving anything: operation %s ended FAILED and no alias changed.\n", o.Service, o.Stage, res.ToGeneration, res.OpID)
		for _, p := range res.Refused {
			_, _ = fmt.Fprintf(out, "  %s\n", p)
		}
	}
	if res.Resumed {
		_, _ = fmt.Fprintln(out, "It finished a revert that had been cut.")
	}
	if len(res.Moved) > 0 {
		_, _ = fmt.Fprintf(out, "Aliases moved to their target version: %s\n", strings.Join(res.Moved, ", "))
	}
	if len(res.AlreadyThere) > 0 {
		_, _ = fmt.Fprintf(out, "Aliases already on their target version: %s\n", strings.Join(res.AlreadyThere, ", "))
	}
	for _, u := range res.Unhealthy {
		_, _ = fmt.Fprintf(out, "Healthcheck FAILED after the revert: %s\n", u)
	}
	for _, w := range res.Warnings {
		_, _ = fmt.Fprintf(out, "Warning: %s\n", w)
	}
	for _, n := range res.Notes {
		_, _ = fmt.Fprintf(out, "Note: %s\n", n)
	}
	if res.Status == model.OpSucceeded {
		_, _ = fmt.Fprintf(out, "Not reverted: %s.\n", strings.Join(recoverpkg.NotReverted, "; "))
	}
}

// loadHealth reads the service the way deploy does (the service directory by --service-dir or by name from
// the git root, service.pkl evaluated for the stage) and computes the healthcheck of each function with the
// deploy's own calculation (deploy.ServiceHealth), as rollback does. A service that cannot be read is not an
// error: the revert goes on and every function is reported as having no healthcheck configured.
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

// revertFn is recover.Revert; tests replace it.
var revertFn = recoverpkg.Revert

// exit ends the process; tests replace it.
var exit = log.Terminate

// wait bounds takeover's wait for a canceled run to end; zero means the defaults (tests shorten it).
var wait struct {
	poll, max time.Duration
}

var revertCmd = newCmd()

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return revertCmd
}
