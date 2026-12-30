// Package deploy orchestrates a service deploy: resolve the service dir,
// evaluate its PKL config, build every function and push it to Lambda.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
	commande "github.com/Drafteame/draft-deploy/internal/pkg/exec"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/pkg/otel"
	"github.com/Drafteame/draft-deploy/internal/pkg/pkl"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/resources"
	"github.com/Drafteame/draft-deploy/internal/secrets"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
	coreplan "github.com/Drafteame/draft-deploy/internal/plan"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Options holds the deploy command inputs. Exactly one of ServiceDir or
// ServiceName must be set.
type Options struct {
	ServiceDir             string
	ServiceName            string
	Function               string
	Stage                  string
	Profile                string
	DryRun                 bool
	Parallel               int
	KeepVersions           int
	Rollout                string
	Source                 string
	RolloutSteps           string
	StepSeconds            int
	BakeSeconds            int
	ErrorThreshold         float64
	MinInvocations         float64
	EvaluationSeconds      int
	MetricsDelaySeconds    int
	StepSecondsSet         bool
	BakeSecondsSet         bool
	ErrorThresholdSet      bool
	MinInvocationsSet      bool
	EvaluationSecondsSet   bool
	MetricsDelaySecondsSet bool
	// TrafficLookbackSeconds (--rollout-traffic-lookback-seconds) is recoverable mode only, like WatchSeconds.
	TrafficLookbackSeconds    int
	TrafficLookbackSecondsSet bool
	// Concurrency (--concurrency) and WatchSeconds (--rollout-watch-seconds) are recoverable mode only
	// (refused otherwise): how many functions of the service run at once, and the observation after
	// 100% of a direct release. The Set fields tell "0" from "not given".
	Concurrency     int
	ConcurrencySet  bool
	WatchSeconds    int
	WatchSecondsSet bool
	// SafeDeploy (--safe-deploy, or DRAFT_DEPLOY_SAFE_DEPLOY=true) turns the CloudWatch watch of dev and feature back on for this
	// deploy (60 s unless --rollout-watch-seconds or service.pkl say otherwise); an error during the watch rolls the release back.
	// It changes nothing in prod (recoverable mode only).
	SafeDeploy bool
	// Reauthorize and ReauthorizeReason (--reauthorize, --reauthorize-reason) deploy a
	// package that was prepared against an older generation (recoverable mode only).
	Reauthorize       bool
	ReauthorizeReason string
	// Reonboard (--reonboard) lets the deploy of a service that left draft-deploy (`exit`) onboard it
	// again first (recoverable mode only).
	Reonboard bool
	// AdoptDrift and AdoptReason (--adopt-drift, --reason) adopt what AWS holds, when
	// it differs from the baseline, as the starting point of this deploy: who and why
	// are recorded (recoverable mode only).
	AdoptDrift  bool
	AdoptReason string
	// AllowIAMRemoval (--allow-iam-removal) makes this deploy the separate one that may
	// only REMOVE IAM permissions (recoverable mode only). It shares --reason with
	// --adopt-drift (AdoptReason) and needs it; it cannot be combined with --adopt-drift.
	AllowIAMRemoval bool
	// AllowRouteRemoval (--allow-route-removal) lets the HTTP API reimport drop the live routes of an
	// API referenced by apiId that the PKL does not declare. It shares --reason with --adopt-drift and
	// needs it. Authorizers and routes with authorization still block.
	AllowRouteRemoval bool
	// ParallelDeploys (--parallel-deploys) is the size of the CI matrix of the release: how many
	// deploys share the Lambda API quota of the account, so each process starts at its fair share
	// of it (recoverable mode only; 0: not given, see Recovery.parallelDeploys).
	ParallelDeploys int
	// WaitBusy (--wait-busy, or DRAFT_DEPLOY_WAIT_BUSY) makes a BUSY service wait, up to that long, until the lease is free (recoverable
	// mode only; 0: off). It also turns on the ordering rule: the newest commit always ends live. AllowOlder (--allow-older) turns that
	// rule off, for a deliberate deploy of an older commit.
	WaitBusy   time.Duration
	AllowOlder bool
}

// Deps is everything Exec reaches for that lives outside the process: the AWS
// SDK configuration and the STS account lookup, the PKL evaluations and the Go
// compilation. Exec runs with DefaultDeps, which is exactly what it did before
// this seam existed; tests (the REG-1 harness at the Exec level) run ExecWith
// with fakes. Every client Exec builds (Lambda, IAM, SSM, HTTP API) is derived
// from the aws.Config LoadAWSConfig returns, so a fake config reaches all of them.
//
// This is also where an opt-in extension has to plug in: a new field must leave
// the default deploy untouched when it is nil/zero (DefaultDeps leaves it unset).
type Deps struct {
	// NewRoleReader builds the IAM reader of the execution role check of the preflight from the run's config. Tests
	// replace it so they never reach AWS; nil keeps the Deployer's own reader.
	NewRoleReader func(awssdk.Config) resources.IAM
	// LoadAWSConfig loads the SDK configuration for a profile.
	LoadAWSConfig func(ctx context.Context, profile string) (awssdk.Config, error)
	// GetAccountID returns the AWS account of cfg (STS GetCallerIdentity).
	GetAccountID func(ctx context.Context, cfg awssdk.Config) (string, error)
	// LoadServiceConfig evaluates service.pkl into the service configuration.
	LoadServiceConfig func(ctx context.Context, serviceDir, stage, accountID, region string) (*config.ServiceConfig, error)
	// BuildAppConfig evaluates config/app/app.pkl and writes the app config.
	BuildAppConfig func(ctx context.Context, serviceDir, stage, accountID string) error
	// NewBuilder returns what compiles and zips one function.
	NewBuilder func(sourcePath, buildTags, goarch string) Packager
	// Recovery is the opt-in of the recoverable deploy (recovery.go). nil, the zero
	// value, is OFF and DefaultDeps does not define it: whoever wants the mode wires
	// it, and even then it only runs when a state table and a package bucket are
	// configured.
	Recovery *Recovery
}

// Packager compiles a function and zips it. The zip lives in a directory of
// its own, which the caller removes.
type Packager interface {
	BuildAndPackage(ctx context.Context) (string, error)
}

// DefaultDeps are the production dependencies of Exec.
func DefaultDeps() Deps {
	return Deps{
		LoadAWSConfig:     aws.LoadConfig,
		NewRoleReader:     func(cfg awssdk.Config) resources.IAM { return resources.NewAWSIAM(cfg) },
		GetAccountID:      aws.GetAccountID,
		LoadServiceConfig: loadServiceConfig,
		BuildAppConfig:    build.AppConfig,
		NewBuilder:        func(sourcePath, buildTags, goarch string) Packager { return build.New(sourcePath, buildTags, goarch) },
	}
}

// Exec evaluates the service PKL config and deploys its functions.
func Exec(ctx context.Context, opts Options) error {
	return ExecWith(ctx, opts, DefaultDeps())
}

// ExecWith is Exec with its dependencies supplied by the caller.
func ExecWith(ctx context.Context, opts Options, deps Deps) (err error) {
	// Root span of the run (a no-op without a provider, see internal/pkg/otel). The recoverable
	// deploy's spans (deploy and below) and the AWS client spans nest under it.
	ctx, span := otel.Tracer().Start(ctx, "draft-deploy deploy", trace.WithAttributes(
		attribute.String("deploy.stage", opts.Stage),
		attribute.String("deploy.source", opts.Source),
		attribute.String("deploy.rollout", opts.Rollout),
		attribute.Bool("deploy.dry_run", opts.DryRun),
	))
	defer func() { otel.End(span, err) }()
	// The deploy span of the recoverable run starts here, not when its state is read: preflight and package are part of it.
	ctx = telemetry.WithEarly(ctx)

	var roleResult *resources.RoleResult
	var synced *secretSync
	defer func() {
		if roleResult != nil && err != nil {
			log.Infof("partial deploy: IAM role %s remained created=%t updated=%t after failure", roleResult.Role.Name, roleResult.Created, roleResult.Updated)
		}
		if err != nil {
			synced.reportFailure()
		}
	}()
	// Opt-in of the recoverable mode: a pure read of the flags and the environment (no
	// client). With no hook, or no state table and package bucket, rec is off.
	rec, err := deps.Recovery.resolve()
	if err != nil {
		return err
	}
	// The reauthorization flags only mean something in recoverable mode: refuse them
	// before any AWS call (evaluated only when one of them is set).
	if (opts.Reauthorize || opts.ReauthorizeReason != "") && !rec.Enabled() {
		return fmt.Errorf("--reauthorize needs --state-table and --package-bucket (the recoverable mode)")
	}
	// Same for --allow-iam-removal: refused before any AWS call.
	if opts.AllowIAMRemoval && !rec.Enabled() {
		return fmt.Errorf("--allow-iam-removal needs --state-table and --package-bucket (the recoverable mode)")
	}
	// Same for the strategy flags: the classic deploy has one rollout, the one it always had.
	if (opts.ConcurrencySet || opts.WatchSecondsSet || opts.TrafficLookbackSecondsSet || opts.TrafficLookbackSeconds != 0) && !rec.Enabled() {
		return fmt.Errorf("--concurrency, --rollout-watch-seconds and --rollout-traffic-lookback-seconds need --state-table and --package-bucket (the recoverable mode)")
	}
	if opts.SafeDeploy && !rec.Enabled() {
		return fmt.Errorf("--safe-deploy needs --state-table and --package-bucket (the recoverable mode)")
	}
	// Same for --parallel-deploys: the classic deploy has no limiter to size.
	if opts.ParallelDeploys != 0 && !rec.Enabled() {
		return fmt.Errorf("--parallel-deploys needs --state-table and --package-bucket (the recoverable mode)")
	}
	// Same for --wait-busy and --allow-older: there is no lease to wait for in the classic deploy.
	if (opts.WaitBusy != 0 || opts.AllowOlder) && !rec.Enabled() {
		return fmt.Errorf("--wait-busy and --allow-older need --state-table and --package-bucket (the recoverable mode)")
	}
	// Same for --adopt-drift and its reason: refused before any AWS call.
	if (opts.AdoptDrift || opts.AdoptReason != "") && !rec.Enabled() {
		return fmt.Errorf("--adopt-drift needs --state-table and --package-bucket (the recoverable mode)")
	}
	serviceDir, err := resolveService(opts.ServiceDir, opts.ServiceName)
	if err != nil {
		return err
	}

	cfg, err := deps.LoadAWSConfig(ctx, opts.Profile)
	if err != nil {
		return err
	}

	accountID, err := deps.GetAccountID(ctx, cfg)
	if err != nil {
		return err
	}

	log.Infof("AWS account: %s, region: %s", accountID, cfg.Region)
	log.Infof("Evaluating PKL config for stage %s...", opts.Stage)

	svcCfg, err := deps.LoadServiceConfig(ctx, serviceDir, opts.Stage, accountID, cfg.Region)
	if err != nil {
		return err
	}

	// The rollout block of service.pkl only means something in recoverable mode. The classic
	// deploy IGNORES it (one warning line), so turning the recoverable mode off still works.
	if svcCfg.Rollout != nil && !rec.Enabled() {
		log.Warnf("service.pkl declares a rollout block: ignored, the classic deploy does not use it (it needs --state-table and --package-bucket)")
		svcCfg.Rollout = nil
	}

	log.Infof("Service: %s (%d functions)", svcCfg.Name, len(svcCfg.Functions))
	span.SetAttributes(
		attribute.String("deploy.service", svcCfg.Name),
		attribute.Int("deploy.functions.count", len(svcCfg.Functions)),
		attribute.String("cloud.region", cfg.Region),
	)
	if len(svcCfg.Skipped) > 0 {
		log.Infof("skipped (disabled for stage %s): %s", svcCfg.Stage, strings.Join(svcCfg.Skipped, ", "))
	}

	funcs, err := selectFunctions(svcCfg, opts.Function)
	if err != nil {
		return err
	}

	if opts.DryRun {
		return printDryRun(svcCfg, funcs, opts.Function)
	}
	if svcCfg.Role == "" {
		svcCfg.Role, err = svcCfg.EffectiveRole(accountID)
		if err != nil {
			return err
		}
	}
	// deferredSplits are the split aliases a resume does not refuse here: the operation it takes over may have split them itself,
	// and only its ledger can tell (run.CheckSplitAliases, before anything is taken). Any other preflight error returns as always.
	var deferredSplits []deployer.RoleCompatibilityError
	// observedState is where the preflight found each alias; firstSplit is the first refusal for an alias that splits traffic.
	var observedState []outcome.Function
	var firstSplit error
	// The preflight reads through the process Limiter, sized for the release before the first call:
	// 30 processes each reading every function of the service would otherwise start unpaced.
	if err := sizeLimiter(rec, deps.Recovery, opts, svcCfg); err != nil {
		return err
	}
	preflightStart := time.Now()
	preflight := deployer.NewWithLambda(cfg, lambdaclient.ClassicLambda(cfg, nil))
	if deps.NewRoleReader != nil {
		preflight = preflight.WithRoles(deps.NewRoleReader(cfg))
	}
	// The reads go out preflightWorkers at a time through that Limiter; what is done with each answer is done in the
	// order of funcs, as when they were read one after the other.
	resolved := make([]config.ResolvedFunction, len(funcs))
	for i, key := range funcs {
		var resolveErr error
		if resolved[i], resolveErr = svcCfg.ResolveFunction(key); resolveErr != nil {
			return resolveErr
		}
	}
	reads := readRoles(ctx, preflight, resolved, preflightWorkers)
	for i := range funcs {
		desired := resolved[i]
		observed, observeErr := reads[i].observed, reads[i].err
		if observeErr != nil {
			if firstSplit != nil {
				break // the split already decides the outcome
			}
			return fmt.Errorf("checking execution role compatibility: %w", observeErr)
		}
		if observed.AliasExists {
			from, to, percent := observed.Split()
			observedState = append(observedState, outcome.Function{Name: desired.AWSName, From: from, To: to, Percent: percent})
		}
		if compatibilityErr := deployer.CheckRoleCompatibility(desired, observed); compatibilityErr != nil {
			var split deployer.RoleCompatibilityError
			if errors.As(compatibilityErr, &split) && split.SplitAlias {
				if rec.Enabled() && deps.Recovery.DeferSplitAlias {
					deferredSplits = append(deferredSplits, split)
					continue
				}
				if firstSplit == nil {
					firstSplit = compatibilityErr // the rest of the functions are still read: the outcome says where each one stands
				}
				continue
			}
			if firstSplit == nil {
				return compatibilityErr
			}
		}
		if change, ok := deployer.RoleChangeOf(desired, observed); ok {
			if err := preflight.VerifyRoleChange(ctx, change); err != nil {
				return err
			}
			log.Infof("[%s] %s", desired.AWSName, change)
		}
	}
	telemetry.EarlyPhase(ctx, telemetry.SpanPreflight, preflightStart, time.Now())
	if firstSplit != nil {
		// An earlier deploy stopped midway: say what to run, and leave an outcome (the deploy fails before it reserves anything).
		firstSplit = fmt.Errorf("%w\nAn earlier deploy of %s left the alias split. Run `draft-deploy status --service-name %s --stage %s` to see the open operation, then finish it with `draft-deploy resume --service-name %s --stage %s` or go back with `draft-deploy rollback --service-name %s --stage %s` (neither needs a takeover first)",
			firstSplit, svcCfg.Name, svcCfg.Name, svcCfg.Stage, svcCfg.Name, svcCfg.Stage, svcCfg.Name, svcCfg.Stage)
		if rec.Enabled() {
			deps.Recovery.writeOutcome(firstSplit, run.Report{ExitCode: run.ExitFailed, Observed: observedState}, run.Input{Service: svcCfg.Name, Stage: svcCfg.Stage})
		}
		return firstSplit
	}
	var policy *deployer.RolloutConfig
	var rollout strategy.Rollout
	if rec.Enabled() {
		// Recoverable mode: flag > service.pkl > default of the stage, with the minimums of the stage.
		rollout, err = resolveRollout(opts, svcCfg)
		if err != nil {
			// Refused before anything is deployed: outcome.json still lists every problem (config_error).
			deps.Recovery.writeOutcome(err, run.Report{ExitCode: run.ExitFailed}, run.Input{Service: svcCfg.Name, Stage: svcCfg.Stage})
			return err
		}
		p := rollout.Policy()
		policy = &p
		log.Infof("Rollout: strategy=%s steps=%v concurrency=%d", rollout.Strategy, rollout.Steps, rollout.Concurrency)
	} else if policy, err = buildRolloutPolicy(opts); err != nil {
		return err
	}
	httpDesired, err := httpapi.Compile(svcCfg)
	if err != nil {
		return fmt.Errorf("compiling HTTP API: %w", err)
	}
	if err := checkFunctionScope(opts.Function, httpDesired); err != nil {
		return err
	}
	routeReason := ""
	if httpDesired, routeReason, err = applyRouteRemoval(opts, httpDesired); err != nil {
		return err
	}
	// Same check as `plan`, before anything is written: a live Serverless schedule rule that no event declares
	// with its ruleName would run next to the one this deploy creates.
	if err := coreplan.CheckServerlessSchedules(ctx, awsclient.EventBridge(cfg), svcCfg, funcs); err != nil {
		if rec.Enabled() {
			deps.Recovery.writeOutcome(err, run.Report{ExitCode: run.ExitFailed, Observed: observedState}, run.Input{Service: svcCfg.Name, Stage: svcCfg.Stage})
		}
		return err
	}
	if httpDesired.Name != "" {
		// Read only, and before the first write of either mode: a mapping key that another API holds (or that is taken while
		// the API does not exist yet) refuses the deploy here, not in the middle of it, after the role and the functions
		// were written. The recoverable mode runs the same check again inside its RECONCILE_HTTP_API step (the world can
		// change in between) but only this one comes before ENSURE_IAM and the functions.
		if rec.Enabled() && httpDesired.Adopted {
			// The routes an earlier deploy declared decide what may go without the flag (see checkHTTPAPI). This check
			// refuses before the recoverable mode runs, so it needs the same record, or it refuses routes that were proven.
			own, ownErr := deps.Recovery.routeOwnership(ctx, rec, recoveryRun{cfg: cfg, accountID: accountID, serviceDir: serviceDir, svcCfg: svcCfg, httpAPI: httpDesired})
			if ownErr != nil {
				err := fmt.Errorf("preflighting HTTP API: %w", ownErr)
				deps.Recovery.writeOutcome(err, run.Report{ExitCode: run.ExitFailed}, run.Input{Service: svcCfg.Name, Stage: svcCfg.Stage})
				return err
			}
			httpDesired.Ownership = own
		}
		client := httpapi.NewAWSClientWithLambda(cfg, accountID, lambdaclient.ClassicLambda(cfg, nil))
		preflighted, preflightErr := httpapi.Preflight(ctx, client, httpDesired)
		if preflightErr != nil {
			err := fmt.Errorf("preflighting HTTP API: %w", preflightErr)
			if rec.Enabled() {
				deps.Recovery.writeOutcome(err, run.Report{ExitCode: run.ExitFailed}, run.Input{Service: svcCfg.Name, Stage: svcCfg.Stage})
			}
			return err
		}
		if !rec.Enabled() {
			// The recoverable steps resolve the API themselves from the desired state they were planned with.
			httpDesired = preflighted
			if len(httpDesired.RoutesToRemove) > 0 {
				log.Info(routeRemovalLogLine(classicActor(), routeReason, httpDesired.RoutesToRemove))
			}
		}
	}
	if rec.Enabled() {
		// Recoverable deploy: from here on the steps are the ledger's, not this function's.
		return deps.Recovery.exec(ctx, rec, recoveryRun{opts: opts, rollout: rollout, observed: observedState, cfg: cfg, accountID: accountID, serviceDir: serviceDir, svcCfg: svcCfg, funcs: funcs, policy: policy, httpAPI: httpDesired, deferredSplits: deferredSplits})
	}
	if svcCfg.Resources != nil && svcCfg.Resources.Role != nil {
		role := svcCfg.Resources.Role
		result, err := resources.EnsureRole(ctx, resources.NewAWSIAM(cfg), svcCfg.Name, svcCfg.Stage, role.Resource, role.TrustServices, selectedPolicies(svcCfg))
		roleResult = &result
		if err != nil {
			return fmt.Errorf("ensuring IAM role %s (created=%t updated=%t): %w", result.Role.Name, result.Created, result.Updated, err)
		}
		if result.Role.ARN != "" {
			svcCfg.Role = result.Role.ARN
		}
		log.Infof("IAM role %s: created=%t updated=%t", result.Role.Name, result.Created, result.Updated)
	}

	log.Info("Resolving SSM references...")

	if err := aws.ResolveSSMRefs(ctx, awsclient.SSM(cfg), svcCfg.Environments(funcs...)...); err != nil {
		return fmt.Errorf("resolving SSM refs: %w", err)
	}

	log.Info("Building app config...")

	if err := deps.BuildAppConfig(ctx, serviceDir, opts.Stage, accountID); err != nil {
		return fmt.Errorf("building app config: %w", err)
	}

	if opts.Function != "" {
		if err := checkSecrets(ctx, secrets.NewAWSSecretsManager(awsclient.SecretsManager(cfg)), awsclient.SSM(cfg), svcCfg, serviceDir); err != nil {
			return fmt.Errorf("checking secrets: %w", err)
		}
	} else {
		synced, err = syncSecrets(ctx, secrets.NewAWSSecretsManager(awsclient.SecretsManager(cfg)), awsclient.SSM(cfg), svcCfg, serviceDir)
		if err != nil {
			return fmt.Errorf("syncing secrets: %w", err)
		}
	}

	d := deployer.NewWithLambda(cfg, lambdaclient.ClassicLambda(cfg, nil))

	start := time.Now()
	var results []*functionResult
	hasHTTPAPI := svcCfg.HTTPAPI != nil || len(httpDesired.Routes) > 0
	if hasHTTPAPI {
		log.Infof("HTTP API deploy selected api=%q name=%q stage=%q routes=%d", httpDesired.APIID, httpDesired.Name, httpDesired.Stage, len(httpDesired.Routes))
		revision, err := gitRevision(ctx, serviceDir)
		if err != nil {
			return fmt.Errorf("resolving HTTP API revision: %w", err)
		}
		client := httpapi.NewAWSClientWithLambda(cfg, accountID, lambdaclient.ClassicLambda(cfg, nil))
		result, err := httpapi.ReconcileWithLogger(ctx, client, client, httpDesired, revision, func(ctx context.Context, _ httpapi.Desired) error {
			log.Infof("HTTP API Lambda deployment starting functions=%d", len(funcs))
			results = deployAll(ctx, d, svcCfg, serviceDir, funcs, opts, policy, deps)
			if failed := countErrors(results); failed > 0 {
				return fmt.Errorf("%d function(s) failed; HTTP API was not promoted", failed)
			}
			return nil
		}, log.Infof)
		if err != nil {
			printSummary(results, time.Since(start))
			return fmt.Errorf("reconciling HTTP API (api=%s previous=%s new=%s promoted=%t): %w", result.APIID, result.PreviousDeploymentID, result.NewDeploymentID, result.StagePromoted, err)
		}
		log.Infof("HTTP API %s: definition reimported=%t, deployment=%s -> %s, promoted=%t", result.APIID, result.DefinitionReimported, result.PreviousDeploymentID, result.NewDeploymentID, result.StagePromoted)
	} else {
		results = deployAll(ctx, d, svcCfg, serviceDir, funcs, opts, policy, deps)
	}

	printSummary(results, time.Since(start))

	if failed := countErrors(results); failed > 0 {
		return fmt.Errorf("%d function(s) failed to deploy", failed)
	}

	return synced.prune(ctx)
}

// checkFunctionScope refuses --function when the service declares ANY HTTP API route (the
// check is service-wide, not per function). Both the default and the recoverable mode pass it
// before anything is written.
func checkFunctionScope(function string, desired httpapi.Desired) error {
	if function != "" && len(desired.Routes) > 0 {
		return fmt.Errorf("--function cannot be combined with HTTP API routes; deploy the service to reconcile the complete API")
	}
	return nil
}

func selectedPolicies(service *config.ServiceConfig) map[string]config.PolicyConfig {
	if service.Resources == nil || service.Resources.Role == nil {
		return nil
	}
	policies := make(map[string]config.PolicyConfig, len(service.Resources.Role.PolicyNames))
	for _, name := range service.Resources.Role.PolicyNames {
		policies[name] = service.Resources.Policies[name]
	}
	return policies
}

func gitRevision(ctx context.Context, serviceDir string) (string, error) {
	output, err := commande.CommandContext(ctx, "git -C "+strconv.Quote(serviceDir)+" rev-parse HEAD")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(output) == "" {
		return "", fmt.Errorf("git returned an empty revision")
	}
	return strings.TrimSpace(output), nil
}

func buildRolloutPolicy(opts Options) (*deployer.RolloutConfig, error) {
	policy := deployer.DefaultRolloutConfig()
	if opts.RolloutSteps != "" {
		steps, err := parseRolloutSteps(opts.RolloutSteps)
		if err != nil {
			return nil, err
		}
		policy.Steps = steps
	}
	if opts.StepSecondsSet || opts.StepSeconds != 0 {
		if opts.StepSeconds < 0 {
			return nil, fmt.Errorf("rollout step seconds cannot be negative")
		}
		policy.Interval = time.Duration(opts.StepSeconds) * time.Second
	}
	if opts.BakeSecondsSet || opts.BakeSeconds != 0 {
		if opts.BakeSeconds < 0 {
			return nil, fmt.Errorf("rollout bake seconds cannot be negative")
		}
		policy.Bake = time.Duration(opts.BakeSeconds) * time.Second
	}
	if opts.ErrorThresholdSet || opts.ErrorThreshold != 0 {
		policy.ErrorRateThreshold = opts.ErrorThreshold
	}
	if opts.MinInvocationsSet || opts.MinInvocations != 0 {
		policy.MinInvocations = opts.MinInvocations
	}
	if opts.EvaluationSecondsSet || opts.EvaluationSeconds != 0 {
		if opts.EvaluationSeconds < 0 {
			return nil, fmt.Errorf("rollout evaluation seconds cannot be negative")
		}
		policy.EvaluationWindow = time.Duration(opts.EvaluationSeconds) * time.Second
	}
	if opts.MetricsDelaySecondsSet || opts.MetricsDelaySeconds != 0 {
		if opts.MetricsDelaySeconds < 0 {
			return nil, fmt.Errorf("rollout metrics delay seconds cannot be negative")
		}
		policy.MetricsDelay = time.Duration(opts.MetricsDelaySeconds) * time.Second
	}
	if err := validateRolloutPolicy(&policy); err != nil {
		return nil, err
	}
	return &policy, nil
}

func validateRolloutPolicy(policy *deployer.RolloutConfig) error {
	if math.IsNaN(policy.ErrorRateThreshold) || math.IsInf(policy.ErrorRateThreshold, 0) || policy.ErrorRateThreshold < 0 || policy.ErrorRateThreshold > 1 {
		return fmt.Errorf("rollout error threshold must be finite and between 0 and 1")
	}
	if math.IsNaN(policy.MinInvocations) || math.IsInf(policy.MinInvocations, 0) || policy.MinInvocations < 0 {
		return fmt.Errorf("rollout minimum invocations must be finite and non-negative")
	}
	if policy.Interval <= 0 {
		return fmt.Errorf("rollout step interval must be greater than zero")
	}
	if policy.EvaluationWindow <= 0 {
		return fmt.Errorf("rollout evaluation window must be greater than zero")
	}
	if policy.Bake < 0 || policy.MetricsDelay < 0 {
		return fmt.Errorf("rollout bake and metrics delay cannot be negative")
	}
	if policy.Interval > 0 && policy.MetricsDelay >= policy.Interval {
		return fmt.Errorf("rollout step interval must be greater than metrics delay")
	}
	// A zero bake intentionally disables the final observation window.
	if policy.Bake > 0 && policy.Bake < policy.MetricsDelay+policy.EvaluationWindow {
		return fmt.Errorf("rollout bake must cover metrics delay and evaluation window")
	}
	return nil
}

func parseRolloutSteps(value string) ([]int, error) {
	parts := strings.Split(value, ",")
	steps := make([]int, 0, len(parts))
	for _, part := range parts {
		step, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || step <= 0 || step > 100 {
			return nil, fmt.Errorf("invalid rollout step %q: use percentages from 1 to 100", part)
		}
		if len(steps) > 0 && step <= steps[len(steps)-1] {
			return nil, fmt.Errorf("rollout steps must be strictly increasing")
		}
		steps = append(steps, step)
	}
	return steps, nil
}

// rolloutStrategy picks the rollout for this deploy. The service does not
// declare one: which strategy a service uses on a given stage is a deployment
// decision CI makes, and it arrives here as --rollout.
func rolloutStrategy(override string) deployer.RolloutStrategy {
	if override != "" {
		return deployer.RolloutStrategy(override)
	}
	return deployer.RolloutStrategyGradual
}

func loadServiceConfig(ctx context.Context, serviceDir, stage, accountID, region string) (*config.ServiceConfig, error) {
	raw, err := pkl.Eval(ctx, serviceDir+"/service.pkl", "json",
		pkl.WithProjectDir(serviceDir),
		pkl.WithEnvs(map[string]string{
			"STAGE":       stage,
			"AWS_ACCOUNT": accountID,
			"AWS_REGION":  region,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("evaluating service config: %w", err)
	}

	svc, err := config.Parse(raw)
	if err != nil {
		return nil, err
	}
	// Every command that reads the service goes through here, so a source
	// directory shared by two functions is refused before anything is built.
	if err := svc.CheckSourceDirs(serviceDir); err != nil {
		return nil, err
	}
	return svc, nil
}

// LoadServiceConfig is shared by deploy and the read-only plan command.
func LoadServiceConfig(ctx context.Context, serviceDir, stage, accountID, region string) (*config.ServiceConfig, error) {
	return loadServiceConfig(ctx, serviceDir, stage, accountID, region)
}

// selectFunctions returns the function keys to deploy, sorted for stable output.
func selectFunctions(svcCfg *config.ServiceConfig, only string) ([]string, error) {
	keys := slices.Sorted(maps.Keys(svcCfg.Functions))

	if only == "" {
		return keys, nil
	}

	if svcCfg.IsSkipped(only) {
		return nil, svcCfg.SkippedError(only)
	}
	if _, ok := svcCfg.Functions[only]; !ok {
		return nil, fmt.Errorf("function %q not found in service config (available: %v)", only, keys)
	}

	return []string{only}, nil
}

func deployAll(ctx context.Context, d *deployer.Deployer, svcCfg *config.ServiceConfig, serviceDir string, funcs []string, opts Options, policy *deployer.RolloutConfig, deps Deps) []*functionResult {
	if len(funcs) == 1 {
		return []*functionResult{deployFunction(ctx, d, svcCfg, serviceDir, funcs[0], opts, policy, deps)}
	}

	maxParallel := opts.Parallel
	if maxParallel <= 0 {
		maxParallel = min(runtime.NumCPU(), len(funcs))
	}

	log.Infof("Deploying %d functions (parallel: %d)", len(funcs), maxParallel)

	results := make([]*functionResult, len(funcs))
	sem := make(chan struct{}, maxParallel)

	var wg sync.WaitGroup

	for i, key := range funcs {
		wg.Add(1)
		sem <- struct{}{}

		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			results[i] = deployFunction(ctx, d, svcCfg, serviceDir, key, opts, policy, deps)
		}()
	}

	wg.Wait()

	return results
}

// preflightWorkers is how many functions the preflight reads at once. The Limiter paces every call, so more workers
// than the control plane rate allows do not read faster: 4 already reach it for a dev release (see
// internal/bench/prepbench), and 8 leave room for the latency of a slow answer.
const preflightWorkers = 8

type roleRead struct {
	observed deployer.RoleObservation
	err      error
}

// readRoles reads the execution role and alias of every function, workers at a time, and returns the answers in
// the order of fns. It does not stop at the first error: the caller decides what an error means for each function.
func readRoles(ctx context.Context, d *deployer.Deployer, fns []config.ResolvedFunction, workers int) []roleRead {
	out := make([]roleRead, len(fns))
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(workers, 1))
	for i := range fns {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out[i].observed, out[i].err = d.ObserveRole(ctx, fns[i].AWSName, fns[i].Alias)
		}()
	}
	wg.Wait()
	return out
}

// sizeLimiter gives the process Limiter the share of this release (--parallel-deploys, the
// environment or service.pkl) before any Lambda call. An invalid value is not reported here: the
// recoverable mode refuses it with the message it always had, before it creates any client.
func sizeLimiter(rec recovery.Config, hook *Recovery, opts Options, svcCfg *config.ServiceConfig) error {
	parallel := 1
	if rec.Enabled() && hook != nil {
		if n, err := hook.parallelDeploys(recoveryRun{opts: opts, svcCfg: svcCfg}); err == nil {
			parallel = n
		}
	}
	_, err := lambdaclient.LimiterFor(parallel)
	return err
}
