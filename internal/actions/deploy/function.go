package deploy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
	"github.com/Drafteame/draft-deploy/internal/pkg/format"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

type functionResult struct {
	funcKey     string
	awsName     string
	version     string
	codeSize    int
	created     bool
	duration    time.Duration
	err         error
	memorySize  int
	timeout     int
	arch        string
	layers      []string
	events      []string
	reserved    *int
	provisioned *int
	prunedCount int
	source      config.DeploySource
	skipped     bool
	skipReason  string
}

func deployFunction(ctx context.Context, d *deployer.Deployer, svcCfg *config.ServiceConfig, serviceDir, funcKey string, opts Options, policy *deployer.RolloutConfig) *functionResult {
	start := time.Now()
	result := &functionResult{funcKey: funcKey}

	defer func() {
		result.duration = time.Since(start)
		if result.err != nil {
			log.Errorf("[%s] deploy failed after %s: %v", result.funcKey, format.Duration(result.duration), result.err)
		}
	}()

	resolved, err := svcCfg.ResolveFunction(funcKey)
	if err != nil {
		result.err = err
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

	logf := prefixLogger(funcKey)
	sourceDir, err := config.FindSourceDir(serviceDir, funcKey)
	if err != nil {
		result.err = err
		return result
	}
	healthEnabled := !opts.SkipHealthcheck && healthSupported(sourceDir, resolved.Events)
	strategy := rolloutStrategy(opts.Rollout)
	source, sourceErr := config.ParseDeploySource(opts.Source)
	if sourceErr != nil {
		result.err = sourceErr
		return result
	}
	result.source = source
	if err := validateHealthPolicy(strategy, healthEnabled, resolved.AllowUnsafeDeploy, opts.SkipHealthcheck); err != nil {
		result.err = err
		return result
	}
	switch {
	case opts.SkipHealthcheck:
		logf("WARNING: healthcheck skipped by --skip-healthcheck; deployment is unsafe")
	case !healthEnabled:
		logf("WARNING: no healthcheck declared; deployment is unsafe")
	}

	builder := build.New(sourceDir, resolved.BuildTags, deployer.GoArch(resolved.Architecture))

	logf("Compiling (%s)...", resolved.Architecture)

	zipPath, err := builder.BuildAndPackage(ctx)
	if err != nil {
		result.err = fmt.Errorf("build: %w", err)
		return result
	}
	defer func() { _ = os.RemoveAll(filepath.Dir(zipPath)) }()

	zipData, err := os.ReadFile(zipPath)
	if err != nil {
		result.err = fmt.Errorf("reading zip: %w", err)
		return result
	}

	result.codeSize = len(zipData)
	logf("Compiled (%s)", format.Size(len(zipData)))

	params := deployer.DeployParams{
		FunctionName:           resolved.AWSName,
		Stage:                  svcCfg.Stage,
		ZipFile:                zipData,
		Alias:                  resolved.Alias,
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
		KeepVersions:           opts.KeepVersions,
		Logf:                   logf,
		HealthEnabled:          healthEnabled,
		HealthPayload:          deployer.BuildHealthPayload(resolved.Events),
		HealthResponseRequired: hasHTTPEvent(resolved.Events),
		RolloutStrategy:        strategy,
		RolloutPolicy:          policy,
		Source:                 source,
	}

	deployResult, err := d.Deploy(ctx, params)
	if err != nil {
		result.err = fmt.Errorf("deploy: %w", err)
		return result
	}

	result.version = deployResult.Version
	result.created = deployResult.Created
	result.prunedCount = deployResult.PrunedCount

	return result
}

func validateHealthPolicy(strategy deployer.RolloutStrategy, healthEnabled, allowUnsafeDeploy, skipped bool) error {
	if strategy != deployer.RolloutStrategyDirect && !healthEnabled && !allowUnsafeDeploy {
		if skipped {
			return fmt.Errorf("--skip-healthcheck requires --rollout direct, or allowUnsafeDeploy: true for a gradual rollout")
		}
		return fmt.Errorf("gradual deployment requires a healthcheck; set allowUnsafeDeploy: true to acknowledge an exception")
	}
	return nil
}

func healthSupported(sourceDir string, events []map[string]any) bool {
	if hasHTTPEvent(events) {
		// The deployer invokes the published version with an API Gateway v2
		// request before publishing its alias, so HTTP handlers have a real
		// preflight even when the source has no framework marker.
		return true
	}
	frameV1 := false
	_ = filepath.WalkDir(sourceDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr == nil && strings.Contains(string(data), "projects/framev2/engine") {
			frameV1 = true
		}
		return nil
	})
	if frameV1 {
		return true
	}
	for _, event := range events {
		for eventType := range event {
			if eventType != "sqs" {
				return false
			}
		}
	}
	return true
}

func hasHTTPEvent(events []map[string]any) bool {
	for _, event := range events {
		if _, ok := event["http"]; ok {
			return true
		}
		if _, ok := event["httpApi"]; ok {
			return true
		}
	}
	return false
}

// prefixLogger returns a LogFunc that tags every line with the function key,
// so parallel deploys stay readable.
func prefixLogger(prefix string) deployer.LogFunc {
	return func(msg string, args ...any) {
		log.Infof("[%s] %s", prefix, fmt.Sprintf(msg, args...))
	}
}
