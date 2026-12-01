// Package resume exposes the `resume` command: continue an interrupted deploy with the package it
// started with, without compiling anything.
package resume

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/cmd/commands/internal/common"
	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// opts are the flags of the command. The ones that describe the service and the rollout are the ones of
// `deploy`: resume reads the same service configuration and policy (the healthcheck, the rollout steps,
// the HTTP API), because the plan is rebuilt from them. Run it with the flags the deploy ran with.
var opts deployaction.Options

// Flags that only resume has.
var (
	packageHash string // an interrupted onboarding has no operation to read the package from: always required there
	repo        string // GitHub owner/name of the run that holds the reservation (default GITHUB_REPOSITORY)
)

var resumeCmd = &cobra.Command{
	Use:   "resume",
	Short: "Continue an interrupted deploy with the same package",
	Long: `Continue the open operation of a service (blocked, or left running by a process that died) with
the package it started with. Nothing is compiled: the package is verified against its hash and a
package that no longer matches is rejected.

  draft-deploy resume --service-name igaming --stage prod --state-table T --package-bucket B

resume takes the turn like takeover: it asks GitHub about the run that holds the reservation and
continues only when that run ended (or can be canceled and ends). Then it reads the ledger, asks AWS
what the step a cut left pending really did, and goes on from there. A validation that was in
flight runs again; nothing is deployed that was not validated. When it ends the operation is closed
(a new baseline, the service free) as if it had never been interrupted.

A deploy that ended FAILED is final and is not resumed: run the deploy again with a NEW --request-id.
A rollback is continued by 'rollback'. A first deploy that died right after reserving the service
(status says the onboarding was interrupted) is finished by resume: it registers the service (baseline
1, generation 1) and the deploy is then run again; pass the package hash of the deploy that died with --package-hash, which is ALWAYS required for it (STATE has no baseline yet to read
the functions from: they come from the package, and baseline 1 is stored again, which is idempotent).

Same flags and environment as deploy: the state table and the package bucket (both are required:
without them this command does nothing), GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT (this process), and a
GitHub token in GITHUB_TOKEN (actions: write). It never reads or prints the value of an environment
variable of the service.

Release commit. The operation records the commit that created it (GITHUB_SHA at the reservation) and resume runs ONLY from
that commit: the policy it applies (IAM, HTTP API, healthchecks, rollout flags) comes from the checkout, over the package
the operation pinned, and a newer main would reconcile IAM and the HTTP API with the new desired state and the functions
with the old package. If GITHUB_SHA is another commit, or the operation recorded none, resume refuses BEFORE writing
anything or calling AWS and says which commit to run it from ("Re-run failed jobs" does). The way out when that commit
cannot be run is rollback or adopt. An interrupted onboarding has no operation yet, so it is outside this rule.

Known limits. (1) A plan that deletes functions, cut in a step that resume closes FAILED (PREFLIGHT, VALIDATE_*,
ENSURE_IAM, RECONCILE_HTTP_API, SYNC_TRIGGERS, or any step cut before its call), cannot be finished forward (X5 refuses a
delete behind a FAILED step): resume blocks before running anything; use rollback or adopt. (2) An operation blocked
before its plan was complete (for example by DRIFT) has nothing to continue: run the deploy again with a new request id,
or adopt with a reason. (3) An alias move (UPDATE_ALIAS) that would have to run first behind a FAILED step blocks with CHECK_FAILED;
use rollback. (4) A step of the ledger is attributed to its function only through the function the ledger names
(STEP.function): a row that does not name one cannot be resumed (it blocks; use rollback or adopt). (5) An interrupted
onboarding stores baseline 1 again from what AWS shows now and the functions of the package: the same content is the
same object, other content is another object and the earlier one stays unused.

Exit codes: 0 the operation closed SUCCEEDED, 1 failed or refused, 2 blocked again, 3 the
onboarding was finished but the package was not deployed, 4 still open, 5 busy (the previous run is
not confirmed ended, or the reservation has not expired: retry later).`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		runCmd(cmd)
		return nil
	},
}

func init() {
	f := resumeCmd.Flags()
	f.StringVar(&opts.ServiceDir, "service-dir", "", "Path to the service directory containing service.pkl")
	f.StringVar(&opts.ServiceName, "service-name", "", "Service name as declared in service.pkl, searched from the git root")
	f.StringVar(&opts.Stage, "stage", "dev", "Deployment stage (feature, dev, prod)")
	f.StringVar(&opts.Profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	f.IntVar(&opts.KeepVersions, "keep-versions", 5, "Number of recent versions to keep per function (0 to disable pruning)")
	f.StringVar(&opts.Rollout, "rollout", "", "Override rollout strategy (gradual, canary, or direct): the one the deploy used")
	f.StringVar(&opts.Source, "source", "local", "Deployment source (local or CI)")
	f.StringVar(&opts.RolloutSteps, "rollout-steps", "", "Rollout percentages, comma-separated: the ones the deploy used")
	f.IntVar(&opts.StepSeconds, "rollout-step-seconds", 0, "Seconds to wait after each rollout step")
	f.IntVar(&opts.BakeSeconds, "rollout-bake-seconds", 0, "Seconds to bake after promoting to 100% (0 disables final observation)")
	f.Float64Var(&opts.ErrorThreshold, "rollout-error-threshold", 0, "Maximum green error rate")
	f.Float64Var(&opts.MinInvocations, "rollout-min-invocations", 0, "Invocation count below which blue is low traffic")
	f.IntVar(&opts.EvaluationSeconds, "rollout-evaluation-seconds", 0, "CloudWatch evaluation window in seconds")
	f.IntVar(&opts.MetricsDelaySeconds, "rollout-metrics-delay-seconds", 0, "CloudWatch metrics delay in seconds")
	f.IntVar(&opts.TrafficLookbackSeconds, "rollout-traffic-lookback-seconds", 0, "Recoverable mode: lookback in seconds (default 300, minimum 180) to classify the traffic of the blue version in canary and gradual")
	f.IntVar(&opts.WatchSeconds, "rollout-watch-seconds", 0, "Recoverable mode: seconds to watch after 100% of a direct release (0 disables)")
	f.IntVar(&opts.Concurrency, "concurrency", 0, "Recoverable mode: functions of the service built and released at once (1..25; default 10, or rollout.concurrency in service.pkl)")
	f.StringVar(&packageHash, "package-hash", "", "Package hash of the deploy that died: required to finish an interrupted first deploy (onboarding), ignored otherwise")
	f.StringVar(&repo, "repo", "", "GitHub repository owner/name of the run that holds the reservation (default GITHUB_REPOSITORY)")
	resumeCmd.MarkFlagsOneRequired("service-dir", "service-name")
	resumeCmd.MarkFlagsMutuallyExclusive("service-dir", "service-name")
}

// Seams for the tests.
var (
	execWith = deployaction.ExecWith
	getenv   = os.Getenv
	exitf    = log.Exitf
	resumeFn = run.Resume
)

func runCmd(cmd *cobra.Command) {
	common.ChDir(cmd)
	for name, set := range map[string]*bool{
		"rollout-step-seconds":             &opts.StepSecondsSet,
		"rollout-bake-seconds":             &opts.BakeSecondsSet,
		"rollout-error-threshold":          &opts.ErrorThresholdSet,
		"rollout-min-invocations":          &opts.MinInvocationsSet,
		"rollout-evaluation-seconds":       &opts.EvaluationSecondsSet,
		"rollout-metrics-delay-seconds":    &opts.MetricsDelaySecondsSet,
		"rollout-watch-seconds":            &opts.WatchSecondsSet,
		"rollout-traffic-lookback-seconds": &opts.TrafficLookbackSecondsSet,
		"concurrency":                      &opts.ConcurrencySet,
	} {
		*set = cmd.Flags().Changed(name)
	}
	if err := execute(cmd.Context(), cmd.OutOrStdout()); err != nil {
		var exit *deployaction.ExitError
		if errors.As(err, &exit) {
			exitf(exit.Code, "resume failed: %v", err)
		}
		exitf(1, "resume failed: %v", err)
	}
}

// execute runs resume through the same preparation as deploy (the service configuration, the policy, the
// clients), with two hooks of the recoverable mode replaced: the package is never compiled, and what runs
// is run.Resume instead of run.Deploy.
func execute(ctx context.Context, out io.Writer) error {
	// Without the opt-in Exec would run the classic deploy: resume must not.
	cfg, err := recovery.Resolve(recovery.Flags, getenv)
	if err != nil {
		return err
	}
	if !cfg.Enabled() {
		return errors.New("resume needs --state-table and --package-bucket (or DRAFT_DEPLOY_STATE_TABLE and DRAFT_DEPLOY_PACKAGE_BUCKET): " +
			"it continues an operation recorded there")
	}
	hook := &deployaction.Recovery{
		DeferSplitAlias: true,
		Flags:           recovery.Flags, Getenv: getenv, Package: resumePackage(packageHash),
		Deploy: func(ctx context.Context, d run.Deps, in run.Input) (run.Report, error) {
			ri, err := resumeInput(in)
			if err != nil {
				return run.Report{ExitCode: run.ExitFailed, Result: "FAILED"}, err
			}
			rep, rerr := resumeFn(ctx, d, ri)
			summarize(out, in, rep)
			return rep, rerr
		},
	}
	deps := deployaction.DefaultDeps()
	deps.Recovery = hook
	return execWith(ctx, opts, deps)
}

// resumeInput adds what only resume needs to the input Exec assembled: the repository and the GitHub client of
// the takeover.
func resumeInput(in run.Input) (run.ResumeInput, error) {
	r := firstNonEmpty(repo, getenv("GITHUB_REPOSITORY"))
	if !recoverpkg.ValidRepo(r) {
		return run.ResumeInput{}, errors.New("resume needs --repo (or GITHUB_REPOSITORY) as owner/name: the repository of the run that holds the reservation")
	}
	token := firstNonEmpty(getenv("GITHUB_TOKEN"), getenv("GH_TOKEN"))
	if token == "" {
		return run.ResumeInput{}, errors.New("resume needs a GitHub token in GITHUB_TOKEN (actions: write) to ask about the previous run")
	}
	return run.ResumeInput{
		Input: in, Repo: r, CheckoutSHA: firstNonEmpty(getenv("GITHUB_SHA")),
		GitHub: &recoverpkg.GitHubREST{Token: token, BaseURL: firstNonEmpty(getenv("GITHUB_API_URL"), recoverpkg.DefaultGitHubAPI)},
	}, nil
}

// resumePackage is the package hook of resume. It NEVER compiles: the package of an operation is the one in the
// bucket, named by the operation. It answers the hash the open operation recorded; with none to read (an interrupted
// onboarding, a request that ended) it answers the one the user passed, possibly empty, and lets run.Resume
// refuse or finish with its own message.
func resumePackage(flagHash string) func(context.Context, deployaction.Options, deployaction.PackageRequest) (string, error) {
	return func(ctx context.Context, _ deployaction.Options, req deployaction.PackageRequest) (string, error) {
		if req.Clients == nil {
			return flagHash, nil
		}
		st, err := store.New(req.Clients.DynamoDB, req.StateTable)
		if err != nil {
			return "", err
		}
		pk := model.PartitionKey(req.Account, req.Region, req.Service, req.Stage)
		state, err := st.GetState(ctx, pk)
		if err != nil || state.ActiveOperationID == "" {
			return flagHash, nil //nolint:nilerr // nothing to read: run.Resume reports it
		}
		op, err := st.GetOp(ctx, pk, state.ActiveOperationID)
		if err != nil {
			return flagHash, nil //nolint:nilerr // an interrupted onboarding has no OP row
		}
		hash, err := recoverpkg.PackageHashOf(op.PackageRef)
		if err != nil {
			return flagHash, nil //nolint:nilerr // run.Resume refuses an operation with no package
		}
		return hash, nil
	}
}

// summarize prints what a person needs: how it ended and the next step. No value of the service's environment.
func summarize(out io.Writer, in run.Input, rep run.Report) {
	var b strings.Builder
	w := func(text string) { _, _ = b.WriteString(text) }
	_, _ = fmt.Fprintf(&b, "resume %s/%s: %s", in.Service, in.Stage, rep.Result)
	if rep.OperationID != "" {
		_, _ = fmt.Fprintf(&b, " (operation %s", rep.OperationID)
		if rep.ClosedGeneration > 0 {
			_, _ = fmt.Fprintf(&b, ", generation %d", rep.ClosedGeneration)
		}
		w(")")
	}
	if rep.Reason != "" {
		_, _ = fmt.Fprintf(&b, ", reason %s", rep.Reason)
	}
	w("\n")
	switch rep.Result {
	case string(model.OpAdopted):
		w("The onboarding of the service was finished. The package was NOT deployed: run the deploy again.\n")
	case string(model.OpBlocked):
		w("The service is blocked again: run `draft-deploy status` for the reason and the command to continue.\n")
	case "BUSY":
		w("The previous run is not confirmed ended or its reservation has not expired: retry later.\n")
	case string(model.OpFailed):
		if rep.FailReason != "" {
			w("A FAILED operation is final: run the deploy again with a NEW --request-id.\n")
		}
	}
	_, _ = out.Write([]byte(b.String()))
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return resumeCmd
}
