// Package deploy orchestrates a service deploy: resolve the service dir,
// evaluate its PKL config, build every function and push it to Lambda.
package deploy

import (
	"context"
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
	"github.com/aws/aws-sdk-go-v2/service/ssm"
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
	"github.com/Drafteame/draft-deploy/internal/resources"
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
}

// Exec evaluates the service PKL config and deploys its functions.
func Exec(ctx context.Context, opts Options) (err error) {
	ctx, span := otel.Tracer().Start(ctx, "draft-deploy deploy", trace.WithAttributes(
		attribute.String("deploy.stage", opts.Stage),
		attribute.String("deploy.source", opts.Source),
		attribute.String("deploy.rollout", opts.Rollout),
		attribute.Bool("deploy.dry_run", opts.DryRun),
	))
	defer func() { otel.End(span, err) }()

	var roleResult *resources.RoleResult
	defer func() {
		if roleResult != nil && err != nil {
			log.Infof("partial deploy: IAM role %s remained created=%t updated=%t after failure", roleResult.Role.Name, roleResult.Created, roleResult.Updated)
		}
	}()

	// Everything up to the first mutation: service lookup, AWS identity, PKL
	// evaluation, role compatibility, HTTP API preflight.
	resolveCtx, resolveSpan := otel.Tracer().Start(ctx, "resolve-configuration")
	serviceDir, cfg, accountID, svcCfg, funcs, err := resolveInputs(resolveCtx, opts)
	if err != nil {
		otel.End(resolveSpan, err)
		return err
	}
	span.SetAttributes(
		attribute.String("deploy.service", svcCfg.Name),
		attribute.Int("deploy.functions.count", len(funcs)),
		attribute.String("cloud.region", cfg.Region),
	)

	if opts.DryRun {
		otel.End(resolveSpan, nil)
		return printDryRun(svcCfg, funcs)
	}
	if svcCfg.Role == "" {
		svcCfg.Role, err = svcCfg.EffectiveRole(accountID)
		if err != nil {
			otel.End(resolveSpan, err)
			return err
		}
	}
	for _, key := range funcs {
		desired, resolveErr := svcCfg.ResolveFunction(key)
		if resolveErr != nil {
			otel.End(resolveSpan, resolveErr)
			return resolveErr
		}
		observed, observeErr := deployer.New(cfg).ObserveRole(resolveCtx, desired.AWSName, desired.Alias)
		if observeErr != nil {
			err = fmt.Errorf("checking execution role compatibility: %w", observeErr)
			otel.End(resolveSpan, err)
			return err
		}
		if compatibilityErr := deployer.CheckRoleCompatibility(desired, observed); compatibilityErr != nil {
			otel.End(resolveSpan, compatibilityErr)
			return compatibilityErr
		}
	}
	policy, err := buildRolloutPolicy(opts)
	if err != nil {
		otel.End(resolveSpan, err)
		return err
	}
	httpDesired, err := httpapi.Compile(svcCfg)
	if err != nil {
		err = fmt.Errorf("compiling HTTP API: %w", err)
		otel.End(resolveSpan, err)
		return err
	}
	if opts.Function != "" && len(httpDesired.Routes) > 0 {
		err = fmt.Errorf("--function cannot be combined with HTTP API routes; deploy the service to reconcile the complete API")
		otel.End(resolveSpan, err)
		return err
	}
	if httpDesired.Name != "" {
		client := httpapi.NewAWSClient(cfg, accountID)
		httpDesired, err = httpapi.Preflight(resolveCtx, client, httpDesired)
		if err != nil {
			err = fmt.Errorf("preflighting HTTP API: %w", err)
			otel.End(resolveSpan, err)
			return err
		}
	}
	otel.End(resolveSpan, nil)

	if svcCfg.Resources != nil && svcCfg.Resources.Role != nil {
		role := svcCfg.Resources.Role
		roleCtx, roleSpan := otel.Tracer().Start(ctx, "ensure-iam-role", trace.WithAttributes(attribute.String("aws.iam.role", role.Resource.Name)))
		result, err := resources.EnsureRole(roleCtx, resources.NewAWSIAM(cfg), svcCfg.Name, svcCfg.Stage, role.Resource, role.TrustServices, selectedPolicies(svcCfg))
		roleResult = &result
		otel.End(roleSpan, err)
		if err != nil {
			return fmt.Errorf("ensuring IAM role %s (created=%t updated=%t): %w", result.Role.Name, result.Created, result.Updated, err)
		}
		if result.Role.ARN != "" {
			svcCfg.Role = result.Role.ARN
		}
		log.Infof("IAM role %s: created=%t updated=%t", result.Role.Name, result.Created, result.Updated)
	}

	log.Info("Resolving SSM references...")

	ssmCtx, ssmSpan := otel.Tracer().Start(ctx, "resolve-ssm-references")
	err = aws.ResolveSSMRefs(ssmCtx, ssm.NewFromConfig(cfg), svcCfg.Environments(funcs...)...)
	otel.End(ssmSpan, err)
	if err != nil {
		return fmt.Errorf("resolving SSM refs: %w", err)
	}

	log.Info("Building app config...")

	buildCtx, buildSpan := otel.Tracer().Start(ctx, "build-app-config")
	err = build.AppConfig(buildCtx, serviceDir, opts.Stage, accountID)
	otel.End(buildSpan, err)
	if err != nil {
		return fmt.Errorf("building app config: %w", err)
	}

	d := deployer.New(cfg)

	start := time.Now()
	var results []*functionResult
	hasHTTPAPI := svcCfg.HTTPAPI != nil || len(httpDesired.Routes) > 0
	ctx, deploySpan := otel.Tracer().Start(ctx, "deploy-functions", trace.WithAttributes(
		attribute.Int("deploy.functions.count", len(funcs)),
		attribute.Bool("deploy.http_api", hasHTTPAPI),
	))
	defer func() {
		deploySpan.SetAttributes(attribute.Int("deploy.functions.failed", countErrors(results)))
		otel.End(deploySpan, err)
	}()
	if hasHTTPAPI {
		log.Infof("HTTP API deploy selected api=%q name=%q stage=%q routes=%d", httpDesired.APIID, httpDesired.Name, httpDesired.Stage, len(httpDesired.Routes))
		revision, err := gitRevision(ctx, serviceDir)
		if err != nil {
			return fmt.Errorf("resolving HTTP API revision: %w", err)
		}
		client := httpapi.NewAWSClient(cfg, accountID)
		result, err := httpapi.ReconcileWithLogger(ctx, client, client, httpDesired, revision, func(ctx context.Context, _ httpapi.Desired) error {
			log.Infof("HTTP API Lambda deployment starting functions=%d", len(funcs))
			results = deployAll(ctx, d, svcCfg, serviceDir, funcs, opts, policy)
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
		results = deployAll(ctx, d, svcCfg, serviceDir, funcs, opts, policy)
	}

	printSummary(results, time.Since(start))

	if failed := countErrors(results); failed > 0 {
		return fmt.Errorf("%d function(s) failed to deploy", failed)
	}

	return nil
}

// resolveInputs performs the read-only part of a deploy: locate the service,
// load AWS config and identity, evaluate the PKL config and select functions.
func resolveInputs(ctx context.Context, opts Options) (serviceDir string, cfg awssdk.Config, accountID string, svcCfg *config.ServiceConfig, funcs []string, err error) {
	serviceDir, err = resolveService(opts.ServiceDir, opts.ServiceName)
	if err != nil {
		return "", awssdk.Config{}, "", nil, nil, err
	}

	cfg, err = aws.LoadConfig(ctx, opts.Profile)
	if err != nil {
		return "", awssdk.Config{}, "", nil, nil, err
	}

	accountID, err = aws.GetAccountID(ctx, cfg)
	if err != nil {
		return "", awssdk.Config{}, "", nil, nil, err
	}

	log.Infof("AWS account: %s, region: %s", accountID, cfg.Region)
	log.Infof("Evaluating PKL config for stage %s...", opts.Stage)

	pklCtx, pklSpan := otel.Tracer().Start(ctx, "evaluate-service-pkl")
	svcCfg, err = loadServiceConfig(pklCtx, serviceDir, opts.Stage, accountID, cfg.Region)
	otel.End(pklSpan, err)
	if err != nil {
		return "", awssdk.Config{}, "", nil, nil, err
	}

	log.Infof("Service: %s (%d functions)", svcCfg.Name, len(svcCfg.Functions))

	funcs, err = selectFunctions(svcCfg, opts.Function)
	if err != nil {
		return "", awssdk.Config{}, "", nil, nil, err
	}

	return serviceDir, cfg, accountID, svcCfg, funcs, nil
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

	return config.Parse(raw)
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

	if _, ok := svcCfg.Functions[only]; !ok {
		return nil, fmt.Errorf("function %q not found in service config (available: %v)", only, keys)
	}

	return []string{only}, nil
}

func deployAll(ctx context.Context, d *deployer.Deployer, svcCfg *config.ServiceConfig, serviceDir string, funcs []string, opts Options, policy *deployer.RolloutConfig) []*functionResult {
	if len(funcs) == 1 {
		return []*functionResult{deployFunction(ctx, d, svcCfg, serviceDir, funcs[0], opts, policy)}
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

			results[i] = deployFunction(ctx, d, svcCfg, serviceDir, key, opts, policy)
		}()
	}

	wg.Wait()

	return results
}
