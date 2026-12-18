package deploy

import (
	"context"
	"fmt"
	gobuild "go/build"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkg/format"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/pkg/otel"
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

func deployFunction(ctx context.Context, d *deployer.Deployer, svcCfg *config.ServiceConfig, serviceDir, funcKey string, opts Options, policy *deployer.RolloutConfig, deps Deps) *functionResult {
	start := time.Now()
	result := &functionResult{funcKey: funcKey}

	ctx, span := otel.Tracer().Start(ctx, "function "+funcKey, trace.WithAttributes(
		attribute.String("faas.name", funcKey),
	))
	defer func() {
		result.duration = time.Since(start)
		if result.err != nil {
			log.Errorf("[%s] deploy failed after %s: %v", result.funcKey, format.Duration(result.duration), result.err)
		}
		span.SetAttributes(
			attribute.String("aws.lambda.function_name", result.awsName),
			attribute.String("aws.lambda.version", result.version),
			attribute.Int("deploy.code_size_bytes", result.codeSize),
			attribute.Bool("deploy.created", result.created),
		)
		otel.End(span, result.err)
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
	sourceDir, err := config.ResolveSourceDir(serviceDir, funcKey, resolved.SourceDir)
	if err != nil {
		result.err = err
		return result
	}
	goarch := deployer.GoArch(resolved.Architecture)
	imports := handlerImports(sourceDir, goarch, resolved.BuildTags)
	engineHandler := usesFramev2Engine(imports)
	healthEnabled := healthSupported(resolved.Events, engineHandler, usesHealthDecorator(imports))
	strategy := rolloutStrategy(opts.Rollout)
	source, sourceErr := config.ParseDeploySource(opts.Source)
	if sourceErr != nil {
		result.err = sourceErr
		return result
	}
	result.source = source
	if err := validateHealthPolicy(strategy, healthEnabled, resolved.AllowUnsafeDeploy); err != nil {
		result.err = err
		return result
	}
	if !healthEnabled {
		logf("WARNING: no healthcheck declared; deployment is unsafe")
	}

	builder := deps.NewBuilder(sourceDir, resolved.BuildTags, goarch)

	logf("Compiling (%s)...", resolved.Architecture)

	buildCtx, buildSpan := otel.Tracer().Start(ctx, "build", trace.WithAttributes(
		attribute.String("deploy.go.arch", goarch),
		attribute.String("deploy.go.build_tags", resolved.BuildTags),
	))
	zipPath, err := builder.BuildAndPackage(buildCtx)
	if err != nil {
		result.err = fmt.Errorf("build: %w", err)
		otel.End(buildSpan, result.err)
		return result
	}
	defer func() { _ = os.RemoveAll(filepath.Dir(zipPath)) }()

	zipData, err := os.ReadFile(zipPath)
	if err != nil {
		result.err = fmt.Errorf("reading zip: %w", err)
		otel.End(buildSpan, result.err)
		return result
	}

	result.codeSize = len(zipData)
	buildSpan.SetAttributes(attribute.Int("deploy.code_size_bytes", len(zipData)))
	otel.End(buildSpan, nil)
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
		Tracing:                resolved.Tracing,
		Layers:                 resolved.Layers,
		Concurrency:            resolved.Concurrency,
		ProvisionedConcurrency: resolved.ProvisionedConcurrency,
		Events:                 resolved.Events,
		Destinations:           resolved.Destinations,
		Tags:                   svcCfg.Tags,
		LogRetentionDays:       resolved.LogRetentionDays,
		KeepVersions:           opts.KeepVersions,
		Logf:                   logf,
		HealthEnabled:          healthEnabled,
		HealthPayload:          deployer.BuildHealthPayload(resolved.Events, engineHandler),
		HealthResponseRequired: hasHTTPEvent(resolved.Events),
		RolloutStrategy:        strategy,
		RolloutPolicy:          policy,
		Source:                 source,
	}

	// The AWS SDK middleware adds one child span per API call under this one
	// (Lambda.UpdateFunctionCode, Lambda.PublishVersion, Lambda.UpdateAlias…).
	deployCtx, deploySpan := otel.Tracer().Start(ctx, "lambda.deploy", trace.WithAttributes(
		attribute.String("aws.lambda.function_name", resolved.AWSName),
		attribute.String("aws.lambda.alias", resolved.Alias),
		attribute.String("deploy.rollout", string(strategy)),
	))
	deployResult, err := d.Deploy(deployCtx, params)
	if err != nil {
		result.err = fmt.Errorf("deploy: %w", err)
		otel.End(deploySpan, result.err)
		return result
	}
	deploySpan.SetAttributes(attribute.String("aws.lambda.version", deployResult.Version))
	otel.End(deploySpan, nil)

	result.version = deployResult.Version
	result.created = deployResult.Created
	result.prunedCount = deployResult.PrunedCount

	return result
}

func validateHealthPolicy(strategy deployer.RolloutStrategy, healthEnabled, allowUnsafeDeploy bool) error {
	if strategy != deployer.RolloutStrategyDirect && !healthEnabled && !allowUnsafeDeploy {
		return fmt.Errorf("gradual deployment requires a healthcheck; set allowUnsafeDeploy: true to acknowledge an exception")
	}
	return nil
}

// healthSupported reports whether a health invocation can skip the handler's
// real work. framev2 engine handlers and handlers using the health decorator
// detect the ping through ClientContext on any trigger. Any other handler
// runs for real, which is only harmless for SQS, where the empty event has no
// records to process.
func healthSupported(events []map[string]any, engineHandler, decoratorHandler bool) bool {
	if hasHTTPEvent(events) {
		// The deployer invokes the published version with an API Gateway v2
		// request before publishing its alias, so HTTP handlers have a real
		// preflight even when the source has no framework marker.
		return true
	}
	if engineHandler || decoratorHandler {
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

// usesFramev2Engine reports whether the handler imports the framev2 engine,
// the same marker the backend-ci healthcheck uses to pick a payload.
func usesFramev2Engine(imports map[string]bool) bool {
	return importsPackage(imports, "projects/framev2/engine")
}

// usesHealthDecorator reports whether the handler imports the lambda
// decorators, which wrap the handler with the health decorator.
func usesHealthDecorator(imports map[string]bool) bool {
	return importsPackage(imports, "pkg/lambda/decorators")
}

// handlerImports returns the imports of the packages under sourceDir as the
// Lambda build sees them: only files that match the build target and tags
// count, so test files, excluded files and comments are ignored.
func handlerImports(sourceDir, goarch, buildTags string) map[string]bool {
	bctx := gobuild.Default
	bctx.GOOS = "linux"
	bctx.GOARCH = goarch
	bctx.CgoEnabled = false
	bctx.BuildTags = strings.FieldsFunc(buildTags, func(r rune) bool { return r == ',' || r == ' ' })

	imports := map[string]bool{}
	_ = filepath.WalkDir(sourceDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return nil
		}
		// The go tool ignores these directories.
		if name := entry.Name(); path != sourceDir && (name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
			return filepath.SkipDir
		}
		pkg, importErr := bctx.ImportDir(path, 0)
		if importErr != nil {
			return nil
		}
		for _, imp := range pkg.Imports {
			imports[imp] = true
		}
		return nil
	})
	return imports
}

// importsPackage reports whether imports holds pkgPath or one of its
// subpackages, under any module path.
func importsPackage(imports map[string]bool, pkgPath string) bool {
	for imp := range imports {
		if strings.HasSuffix(imp, "/"+pkgPath) || strings.Contains(imp, "/"+pkgPath+"/") {
			return true
		}
	}
	return false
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
