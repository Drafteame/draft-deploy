package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/build"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkl"
)

var deployFlags struct {
	serviceDir    string
	function      string
	stage         string
	alias         string
	otelConfigDir string
	dryRun        bool
	parallel      int
	keepVersions  int
}

var deployCmd = &cobra.Command{
	Use:          "deploy",
	Short:        "Deploy Lambda functions from PKL service config",
	SilenceUsage: true,
	Long: `Evaluate service.pkl, build, and deploy Lambda functions.

Deploy all functions in a service:

  draft-deploy deploy --service-dir ./services/recommendations --stage dev

Deploy a single function:

  draft-deploy deploy --service-dir ./services/recommendations --stage dev --function consumerecommendations

The deploy flow per function:
  pkl eval → resolve SSM refs → build → update code → update config → set concurrency → publish version → update alias`,
	RunE: runDeploy,
}

func init() {
	deployCmd.Flags().StringVar(&deployFlags.serviceDir, "service-dir", "", "Path to the service directory containing service.pkl (required)")
	deployCmd.Flags().StringVar(&deployFlags.function, "function", "", "Deploy a single function by key (omit to deploy all)")
	deployCmd.Flags().StringVar(&deployFlags.stage, "stage", "dev", "Deployment stage (feature, dev, prod)")
	deployCmd.Flags().StringVar(&deployFlags.alias, "alias", "live", "Alias to update after publishing")
	deployCmd.Flags().StringVar(&deployFlags.otelConfigDir, "otel-config", "", "Path to OTel collector config directory (e.g. config/otel-layer)")
	deployCmd.Flags().BoolVar(&deployFlags.dryRun, "dry-run", false, "Evaluate config and resolve SSM refs without deploying")
	deployCmd.Flags().IntVar(&deployFlags.parallel, "parallel", 0, "Max parallel function deploys (default: min(numFunctions, numCPU))")
	deployCmd.Flags().IntVar(&deployFlags.keepVersions, "keep-versions", 5, "Number of recent versions to keep per function (0 to disable pruning)")

	_ = deployCmd.MarkFlagRequired("service-dir")

	rootCmd.AddCommand(deployCmd)
}

type functionResult struct {
	funcKey            string
	awsName            string
	version            string
	codeSize           int
	created            bool
	duration           time.Duration
	err                error
	memorySize         int
	timeout            int
	arch               string
	layers             []string
	events             []string
	reserved    *int
	provisioned *int
	prunedCount int
}

func runDeploy(cmd *cobra.Command, _ []string) error {
	ctx, cancel := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return fmt.Errorf("loading AWS config: %w", err)
	}

	identity, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return fmt.Errorf("getting AWS account ID: %w", err)
	}

	accountID := *identity.Account
	region := cfg.Region

	fmt.Printf("AWS account: %s, region: %s\n", accountID, region)
	fmt.Printf("Evaluating PKL config for stage %s...\n", deployFlags.stage)

	svcCfg, err := pkl.EvalService(ctx, deployFlags.serviceDir, deployFlags.stage, accountID, region)
	if err != nil {
		return fmt.Errorf("evaluating service config: %w", err)
	}

	fmt.Printf("Service: %s (%d functions)\n", svcCfg.Name, len(svcCfg.Functions))

	if svcCfg.Deploy != nil && svcCfg.Deploy.Skip != nil {
		if skip, ok := svcCfg.Deploy.Skip[svcCfg.Stage]; ok && skip {
			fmt.Printf("Deploy skipped for stage %s\n", svcCfg.Stage)
			return nil
		}
	}

	if !deployFlags.dryRun {
		fmt.Printf("Resolving SSM references...\n")

		resolvedEnv, err := config.ResolveSSMRefs(ctx, svcCfg.Region, svcCfg.Environment)
		if err != nil {
			return fmt.Errorf("resolving SSM refs: %w", err)
		}

		svcCfg.Environment = resolvedEnv
	}

	funcs := make([]string, 0, len(svcCfg.Functions))
	if deployFlags.function != "" {
		if _, ok := svcCfg.Functions[deployFlags.function]; !ok {
			return fmt.Errorf("function %q not found in service config (available: %v)", deployFlags.function, functionKeys(svcCfg))
		}

		funcs = append(funcs, deployFlags.function)
	} else {
		for k := range svcCfg.Functions {
			funcs = append(funcs, k)
		}
	}

	if deployFlags.dryRun {
		for _, funcKey := range funcs {
			resolved, err := svcCfg.ResolveFunction(funcKey)
			if err != nil {
				return err
			}

			fmt.Printf("\n--- %s ---\n", resolved.AWSName)
			fmt.Printf("  timeout:    %ds\n", resolved.Timeout)
			fmt.Printf("  memory:     %dMB\n", resolved.MemorySize)
			fmt.Printf("  role:       %s\n", resolved.Role)
			fmt.Printf("  arch:       %s\n", resolved.Architecture)
			fmt.Printf("  env vars:   %d\n", len(resolved.Environment))

			if resolved.Concurrency != nil {
				fmt.Printf("  reserved:    %d\n", *resolved.Concurrency)
			}

			if resolved.ProvisionedConcurrency != nil {
				fmt.Printf("  provisioned: %d\n", *resolved.ProvisionedConcurrency)
			}

			if resolved.VPC != nil {
				fmt.Printf("  vpc:        %d SGs, %d subnets\n", len(resolved.VPC.SecurityGroupIDs), len(resolved.VPC.SubnetIDs))
			}

			if len(resolved.Layers) > 0 {
				fmt.Printf("  layers:     %d\n", len(resolved.Layers))
			}

			for _, event := range resolved.Events {
				for eventType, cfg := range event {
					switch eventType {
					case "sqs":
						if m, ok := cfg.(map[string]any); ok {
							fmt.Printf("  event:      sqs → %s\n", m["arn"])
						}
					case "kinesis":
						if m, ok := cfg.(map[string]any); ok {
							fmt.Printf("  event:      kinesis → %s\n", m["arn"])
						}
					case "eventBridge":
						fmt.Printf("  event:      eventBridge rule\n")
					case "schedule":
						if m, ok := cfg.(map[string]any); ok {
							fmt.Printf("  event:      schedule → %s\n", m["rate"])
						}
					}
				}
			}
		}

		fmt.Printf("\nDry run complete.\n")

		return nil
	}

	fmt.Printf("Building app config...\n")

	if err := build.BuildAppConfig(ctx, deployFlags.serviceDir, deployFlags.stage, accountID); err != nil {
		return fmt.Errorf("building app config: %w", err)
	}

	d, err := deployer.New(ctx, svcCfg.Region)
	if err != nil {
		return fmt.Errorf("creating deployer: %w", err)
	}

	if deployFlags.otelConfigDir != "" && len(svcCfg.Layers) > 0 {
		configLayerArn, err := d.EnsureOtelConfigLayer(ctx, deployFlags.otelConfigDir, svcCfg.Stage, svcCfg.Architecture, deployFlags.keepVersions)
		if err != nil {
			return fmt.Errorf("ensuring OTel config layer: %w", err)
		}

		svcCfg.Layers = append(svcCfg.Layers, configLayerArn)
	}

	deployStart := time.Now()
	fmt.Println()

	var results []*functionResult

	if len(funcs) == 1 {
		results = []*functionResult{deployFunction(ctx, svcCfg, funcs[0], d)}
	} else {
		maxParallel := deployFlags.parallel
		if maxParallel <= 0 {
			maxParallel = runtime.NumCPU()
			if len(funcs) < maxParallel {
				maxParallel = len(funcs)
			}
		}

		fmt.Printf("Deploying %d functions (parallel: %d)\n\n", len(funcs), maxParallel)

		results = make([]*functionResult, len(funcs))
		sem := make(chan struct{}, maxParallel)

		var wg sync.WaitGroup

		for i, funcKey := range funcs {
			wg.Add(1)
			sem <- struct{}{}

			go func(idx int, key string) {
				defer wg.Done()
				defer func() { <-sem }()

				results[idx] = deployFunction(ctx, svcCfg, key, d)
			}(i, funcKey)
		}

		wg.Wait()
	}

	printSummary(results, time.Since(deployStart))

	for _, r := range results {
		if r.err != nil {
			return fmt.Errorf("%d function(s) failed to deploy", countErrors(results))
		}
	}

	return nil
}

func deployFunction(ctx context.Context, svcCfg *config.ServiceConfig, funcKey string, d *deployer.Deployer) *functionResult {
	start := time.Now()
	result := &functionResult{funcKey: funcKey}

	resolved, err := svcCfg.ResolveFunction(funcKey)
	if err != nil {
		result.err = err
		result.duration = time.Since(start)
		return result
	}

	result.awsName = resolved.AWSName
	result.memorySize = resolved.MemorySize
	result.timeout = resolved.Timeout
	result.arch = resolved.Architecture
	result.reserved = resolved.Concurrency
	result.provisioned = resolved.ProvisionedConcurrency
	result.layers = resolved.Layers
	result.events = formatEvents(resolved.Events)

	logf := deployer.PrefixLogger(funcKey)

	sourceDir, err := config.FindSourceDir(deployFlags.serviceDir, funcKey)
	if err != nil {
		result.err = err
		result.duration = time.Since(start)
		return result
	}

	goarch := deployer.GoArch(resolved.Architecture)
	builder := build.New(sourceDir, resolved.BuildTags, goarch)

	logf("Compiling (%s)...", resolved.Architecture)

	zipPath, err := builder.BuildAndPackage(ctx)
	if err != nil {
		result.err = fmt.Errorf("build: %w", err)
		result.duration = time.Since(start)
		return result
	}
	defer os.Remove(zipPath)

	zipData, err := os.ReadFile(zipPath)
	if err != nil {
		result.err = fmt.Errorf("reading zip: %w", err)
		result.duration = time.Since(start)
		return result
	}

	result.codeSize = len(zipData)
	logf("Compiled (%s)", formatSize(len(zipData)))

	params := deployer.DeployParams{
		FunctionName:           resolved.AWSName,
		ZipFile:                zipData,
		Alias:                  deployFlags.alias,
		Timeout:                resolved.Timeout,
		MemorySize:             resolved.MemorySize,
		Role:                   resolved.Role,
		Runtime:                resolved.Runtime,
		Architecture:           resolved.Architecture,
		Environment:            resolved.Environment,
		VPC:                    resolved.VPC,
		Layers:                 resolved.Layers,
		Concurrency:            resolved.Concurrency,
		ProvisionedConcurrency: resolved.ProvisionedConcurrency,
		Events:                 resolved.Events,
		Destinations:           resolved.Destinations,
		Tags:                   svcCfg.Tags,
		KeepVersions:           deployFlags.keepVersions,
		Logf:                   logf,
	}

	deployResult, err := d.Deploy(ctx, params)
	if err != nil {
		result.err = fmt.Errorf("deploy: %w", err)
		result.duration = time.Since(start)
		return result
	}

	result.version = deployResult.Version
	result.created = deployResult.Created
	result.prunedCount = deployResult.PrunedCount
	result.duration = time.Since(start)

	return result
}

func printSummary(results []*functionResult, totalDuration time.Duration) {
	succeeded := 0
	failed := 0
	created := 0

	for _, r := range results {
		if r.err != nil {
			failed++
		} else {
			succeeded++
			if r.created {
				created++
			}
		}
	}

	fmt.Println()

	switch {
	case failed > 0:
		fmt.Printf("Deploy: %d/%d functions succeeded, %d failed (total: %s)\n",
			succeeded, len(results), failed, formatDuration(totalDuration))
	case created == len(results):
		fmt.Printf("Deploy complete: %d/%d functions created (total: %s)\n",
			len(results), len(results), formatDuration(totalDuration))
	case created > 0:
		fmt.Printf("Deploy complete: %d/%d functions (%d created) (total: %s)\n",
			succeeded, len(results), created, formatDuration(totalDuration))
	default:
		fmt.Printf("Deploy complete: %d/%d functions (total: %s)\n",
			succeeded, len(results), formatDuration(totalDuration))
	}

	fmt.Println()

	maxKeyLen := 0
	for _, r := range results {
		if len(r.funcKey) > maxKeyLen {
			maxKeyLen = len(r.funcKey)
		}
	}

	for _, r := range results {
		if r.err != nil {
			fmt.Fprintf(os.Stderr, "  ✘ %-*s  %s\n", maxKeyLen, r.funcKey, r.err)
			continue
		}

		tag := ""
		if r.created {
			tag = "  (created)"
		}

		fmt.Printf("  ✔ %-*s  v%-4s  %-9s  deploy: %s%s\n",
			maxKeyLen, r.funcKey,
			r.version,
			formatSize(r.codeSize),
			formatDuration(r.duration),
			tag,
		)

		configLine := fmt.Sprintf("memory: %d MB, timeout: %ds, arch: %s",
			r.memorySize, r.timeout, r.arch)

		if r.reserved != nil {
			configLine += fmt.Sprintf(", reserved: %d", *r.reserved)
		}

		if r.provisioned != nil {
			configLine += fmt.Sprintf(", provisioned: %d", *r.provisioned)
		}

		fmt.Printf("    ↳ %s\n", configLine)

		if r.created {
			if len(r.layers) > 0 {
				fmt.Printf("    ↳ layers: %s\n", formatLayerNames(r.layers))
			}

			for _, e := range r.events {
				fmt.Printf("    ↳ event: %s\n", e)
			}
		}
	}

	fmt.Println()
}

func formatSize(bytes int) string {
	const mb = 1024 * 1024
	const kb = 1024

	if bytes >= mb {
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(mb))
	}

	return fmt.Sprintf("%.1f KB", float64(bytes)/float64(kb))
}

func formatDuration(d time.Duration) string {
	if d >= time.Minute {
		m := int(d.Minutes())
		s := int(d.Seconds()) % 60
		return fmt.Sprintf("%dm %ds", m, s)
	}

	return fmt.Sprintf("%.1fs", d.Seconds())
}

func formatLayerNames(arns []string) string {
	names := make([]string, len(arns))

	for i, arn := range arns {
		parts := strings.Split(arn, ":")
		if len(parts) >= 8 {
			names[i] = parts[6] + ":" + parts[7]
		} else {
			names[i] = arn
		}
	}

	return strings.Join(names, ", ")
}

func formatEvents(events []map[string]any) []string {
	var result []string

	for _, event := range events {
		for eventType, cfg := range event {
			switch eventType {
			case "sqs":
				if m, ok := cfg.(map[string]any); ok {
					if arn, ok := m["arn"].(string); ok {
						result = append(result, fmt.Sprintf("sqs → %s", deployer.ShortARN(arn)))
					}
				}
			case "kinesis":
				if m, ok := cfg.(map[string]any); ok {
					if arn, ok := m["arn"].(string); ok {
						result = append(result, fmt.Sprintf("kinesis → %s", deployer.ShortARN(arn)))
					}
				}
			case "eventBridge":
				result = append(result, "eventBridge rule")
			case "schedule":
				if m, ok := cfg.(map[string]any); ok {
					if rate, ok := m["rate"].(string); ok {
						result = append(result, fmt.Sprintf("schedule → %s", rate))
					}
				}
			}
		}
	}

	return result
}

func countErrors(results []*functionResult) int {
	count := 0

	for _, r := range results {
		if r.err != nil {
			count++
		}
	}

	return count
}

func functionKeys(cfg *config.ServiceConfig) []string {
	keys := make([]string, 0, len(cfg.Functions))
	for k := range cfg.Functions {
		keys = append(keys, k)
	}

	return keys
}
