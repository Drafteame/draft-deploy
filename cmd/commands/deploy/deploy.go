// Package deploy exposes the `deploy` command.
package deploy

import (
	"errors"
	"fmt"
	"github.com/aws/smithy-go"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/cmd/commands/internal/common"
	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

var opts deployaction.Options

var deployCmd = &cobra.Command{
	Use:   "deploy",
	Short: "Deploy Lambda functions from PKL service config",
	Long: `Evaluate service.pkl, build, and deploy Lambda functions.

The service is selected either by path (--service-dir) or by name
(--service-name), which searches the git repository for a service.pkl
declaring that name.

Deploy all functions in a service:

  draft-deploy deploy --service-name igaming --stage dev
  draft-deploy deploy --service-dir ./services/igaming --stage dev

Deploy a single function with an explicit AWS profile:

  draft-deploy deploy --service-name igaming --stage dev --function userwinningsreview --profile draftea-dev

Every function publishes to the Lambda alias defined in service.pkl
(platform default "live"); all triggers bind to the alias, never to $LATEST.

The deploy flow per function:
  pkl eval → resolve SSM refs → build → update code → update config → set concurrency → publish version → update alias → sync events

When service.pkl declares secrets, the deploy first adds and modifies the keys
of its EJSON file in the service's Secrets Manager secret, and deletes the keys
removed from the file once every function deployed. --function only checks the
secret and warns when it is out of date; --dry-run does not decrypt the file.
See docs/secrets.md.`,
	Run: run,
}

func init() {
	f := deployCmd.Flags()

	f.StringVar(&opts.ServiceDir, "service-dir", "", "Path to the service directory containing service.pkl")
	f.StringVar(&opts.ServiceName, "service-name", "", "Service name as declared in service.pkl, searched from the git root")
	f.StringVar(&opts.Function, "function", "", "Deploy a single function by key (omit to deploy all)")
	f.StringVar(&opts.Stage, "stage", "dev", "Deployment stage (feature, dev, prod)")
	f.StringVar(&opts.Profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	f.BoolVar(&opts.DryRun, "dry-run", false, "Print the resolved function config without deploying")
	f.IntVar(&opts.Parallel, "parallel", 0, "Max parallel function deploys (default: min(numFunctions, numCPU))")
	f.IntVar(&opts.KeepVersions, "keep-versions", 5, "Number of recent versions to keep per function (0 to disable pruning)")
	f.StringVar(&opts.Rollout, "rollout", "", "Override rollout strategy (direct or gradual; an unknown value, and the retired canary, is an error in the recoverable mode)")
	f.StringVar(&opts.Source, "source", "local", "Deployment source (local or CI)")
	f.StringVar(&opts.RolloutSteps, "rollout-steps", "", "Rollout percentages, comma-separated (e.g. 5,10,15,20); 100% is added after the last step")
	f.IntVar(&opts.StepSeconds, "rollout-step-seconds", 0, "Seconds to wait after each rollout step")
	f.IntVar(&opts.BakeSeconds, "rollout-bake-seconds", 0, "Seconds to bake after promoting to 100% (0 disables final observation)")
	f.Float64Var(&opts.ErrorThreshold, "rollout-error-threshold", 0, "Maximum green error rate")
	f.Float64Var(&opts.MinInvocations, "rollout-min-invocations", 0, "Invocation count below which blue is low traffic")
	f.IntVar(&opts.EvaluationSeconds, "rollout-evaluation-seconds", 0, "CloudWatch evaluation window in seconds")
	f.IntVar(&opts.MetricsDelaySeconds, "rollout-metrics-delay-seconds", 0, "CloudWatch metrics delay in seconds")
	f.IntVar(&opts.TrafficLookbackSeconds, "rollout-traffic-lookback-seconds", 0, "Recoverable mode: lookback in seconds (default 300, minimum 180) to classify the traffic of the blue version in gradual")
	f.IntVar(&opts.WatchSeconds, "rollout-watch-seconds", 0, "Recoverable mode: seconds to watch after 100% of a direct release (0 disables)")
	f.IntVar(&opts.Concurrency, "concurrency", 0, "Recoverable mode: functions of the service built and released at once (1..25; default 10, or rollout.concurrency in service.pkl)")

	f.BoolVar(&opts.Reauthorize, "reauthorize", false, "Recoverable mode: deploy a package prepared against an older generation (records who and why)")
	f.BoolVar(&opts.Reonboard, "reonboard", false, "Recoverable mode: onboard again a service that left draft-deploy (`exit`) before deploying it")
	f.StringVar(&opts.ReauthorizeReason, "reauthorize-reason", "", "Reason recorded by --reauthorize")

	f.BoolVar(&opts.AdoptDrift, "adopt-drift", false, "Recoverable mode: if AWS differs from the baseline (drift) and the service is free, adopt what AWS holds as the starting point and deploy on top of it (needs --reason)")
	f.StringVar(&opts.AdoptReason, "reason", "", "Reason recorded by --adopt-drift, --allow-iam-removal or --allow-route-removal (who acts is the CI actor, GITHUB_ACTOR)")

	f.BoolVar(&opts.AllowIAMRemoval, "allow-iam-removal", false, "Recoverable mode: a separate deploy that may only REMOVE IAM permissions (no code or configuration change; needs --reason)")

	f.BoolVar(&opts.AllowRouteRemoval, "allow-route-removal", false, "HTTP API referenced by apiId: let the reimport REMOVE the live routes service.pkl does not declare (they are listed in the log; needs --reason). Authorizers and routes with authorization still block")

	f.DurationVar(&opts.WaitBusy, "wait-busy", 0, "Recoverable mode: when another deploy holds the service, wait for its lease up to this long (15m without a value, or DRAFT_DEPLOY_WAIT_BUSY) and then deploy; also makes the newest commit always end live (a deploy of a commit that is already live or older does nothing)")
	f.Lookup("wait-busy").NoOptDefVal = runpkg.DefaultWaitBusy.String()
	f.BoolVar(&opts.AllowOlder, "allow-older", false, "Recoverable mode: with --wait-busy, deploy this commit even when a newer one is already live (a deliberate deploy of an older commit; or DRAFT_DEPLOY_ALLOW_OLDER=true)")
	f.IntVar(&opts.ParallelDeploys, "parallel-deploys", 0, "Recoverable mode: how many deploys of the release (the CI matrix size) share the Lambda API quota of the account; sets the request rate of this process (default 1, or DRAFT_DEPLOY_PARALLEL_DEPLOYS, or rollout.parallelDeploys in service.pkl)")

	f.BoolVar(&opts.SafeDeploy, "safe-deploy", false, "Recoverable mode: in dev and feature, watch CloudWatch for 60 s after 100% (off by default there) and roll back on an error during the watch; or DRAFT_DEPLOY_SAFE_DEPLOY=true. No effect in prod, which always rolls out progressively")

	deployCmd.MarkFlagsOneRequired("service-dir", "service-name")
	deployCmd.MarkFlagsMutuallyExclusive("service-dir", "service-name")
}

func run(cmd *cobra.Command, _ []string) {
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

	if opts.WaitBusy == 0 {
		w, err := runpkg.WaitBusyFromEnv(os.Getenv)
		if err != nil {
			log.Exitf(1, "deploy failed: %v", err)
		}
		opts.WaitBusy = w
	}
	if !opts.AllowOlder {
		opts.AllowOlder = strings.EqualFold(os.Getenv(runpkg.EnvAllowOlder), "true")
	}
	if !opts.SafeDeploy {
		opts.SafeDeploy = strings.EqualFold(os.Getenv(strategy.EnvSafeDeploy), "true")
	}
	deps := deployaction.DefaultDeps()
	deps.Recovery = recoveryHook() // inert without --state-table and --package-bucket
	if err := deployaction.ExecWith(cmd.Context(), opts, deps); err != nil {
		warn, line, code := endOfDeploy(err)
		if warn {
			log.Warn(line)
			log.Terminate(code)
		}
		log.Exit(code, line)
	}
}

// endOfDeploy is what the command says and exits with when the deploy returned err. A run stopped from outside at a clean cut (nothing
// half done, the reservation released) is not a failure: a warning "deploy interrupted: ...", exit code as ever (4). Everything else is
// "deploy failed: ..." at error level.
func endOfDeploy(err error) (warn bool, line string, code int) {
	code = 1
	var exit *deployaction.ExitError
	if errors.As(err, &exit) {
		code = exit.Code
	}
	var interrupted *runpkg.InterruptedError
	if errors.As(err, &interrupted) {
		return true, fmt.Sprintf("deploy interrupted: %v", err), code
	}
	return false, fmt.Sprintf("deploy failed: %v%s", err, awsDetail(err)), code
}

// awsDetail is the message AWS returned for the failure, for the log only: the step
// error keeps the code, and the message says why (a bad parameter, a refused call).
// It never goes to telemetry (see TestStepSpanTelemetry), so it is cut to 300 characters.
func awsDetail(err error) string {
	var api smithy.APIError
	if !errors.As(err, &api) {
		return ""
	}
	msg := strings.TrimSpace(api.ErrorMessage())
	if msg == "" {
		return ""
	}
	if len(msg) > 300 {
		msg = msg[:300] + "..."
	}
	return fmt.Sprintf(" [aws %s: %s]", api.ErrorCode(), msg)
}

func GetCmd() *cobra.Command {
	return deployCmd
}
