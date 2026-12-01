package deployer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cloudwatchtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

const (
	defaultErrorRateThreshold = 0.0075
	defaultMinInvocations     = 50
	healthCheckInterval       = time.Minute
	rolloutStepInterval       = 3 * time.Minute
	rolloutBakeDuration       = 3 * time.Minute
	rolloutEvaluationWindow   = 2 * time.Minute
	rolloutMetricsDelay       = time.Minute
)

type RolloutStrategy string

const (
	RolloutStrategyDirect  RolloutStrategy = "direct"
	RolloutStrategyGradual RolloutStrategy = "gradual"
	RolloutStrategyCanary  RolloutStrategy = "canary"
)

// RolloutConfig contains the deliberately conservative first version of the
// blue-green policy. It is a type rather than CLI flags so a future control
// plane can provide per-service values without changing the deployer API.
type RolloutConfig struct {
	Steps              []int
	Interval           time.Duration
	Bake               time.Duration
	EvaluationWindow   time.Duration
	MetricsDelay       time.Duration
	ErrorRateThreshold float64
	MinInvocations     float64
	// TrafficLookback, when positive, is the lookback the recoverable mode classifies the traffic of the blue version
	// with, independent of the evaluation window. Zero keeps the evaluation window (the classic deploy never sets it).
	TrafficLookback time.Duration
	// Strict is set for the strict stages (prod and any other that is not dev or feature): only there the recoverable mode
	// classifies the traffic of the blue version with the rate that can reach MinInvocations (strategy.RequiredBlueInvocations).
	Strict bool
}

func DefaultRolloutConfig() RolloutConfig {
	return RolloutConfig{
		Steps:    []int{10, 50, 100},
		Interval: rolloutStepInterval,
		// The MVP has no service-level OBSERVING state yet, so retain a
		// per-function bake after 100% promotion. Etapa 1 replaces it with
		// service-level observation.
		Bake:               rolloutBakeDuration,
		EvaluationWindow:   rolloutEvaluationWindow,
		MetricsDelay:       rolloutMetricsDelay,
		ErrorRateThreshold: defaultErrorRateThreshold,
		MinInvocations:     defaultMinInvocations,
	}
}

type RolloutResult struct {
	Version        string
	BlueVersion    string
	Strategy       string
	FinalPercent   int
	RollbackReason string
}

type versionMetrics struct {
	Errors               float64
	Invocations          float64
	InvocationDatapoints int
}

type aliasState struct {
	ARN      string
	Version  string
	Revision string
	Weights  map[string]float64
}

func (d *Deployer) getAlias(ctx context.Context, functionName, alias string) (aliasState, error) {
	out, err := d.lambda.GetAlias(ctx, &lambda.GetAliasInput{
		FunctionName: aws.String(functionName),
		Name:         aws.String(alias),
	})
	if err != nil {
		var notFound *types.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return aliasState{}, nil
		}
		return aliasState{}, err
	}

	weights := map[string]float64{}
	if out.RoutingConfig != nil {
		for version, weight := range out.RoutingConfig.AdditionalVersionWeights {
			weights[version] = weight
		}
	}

	return aliasState{
		ARN:      aws.ToString(out.AliasArn),
		Version:  aws.ToString(out.FunctionVersion),
		Revision: aws.ToString(out.RevisionId),
		Weights:  weights,
	}, nil
}

func (d *Deployer) forceResolveAlias(ctx context.Context, functionName, alias, version string) error {
	state, err := d.getAlias(ctx, functionName, alias)
	if err != nil {
		return err
	}
	if state.Version == "" {
		return fmt.Errorf("alias %s does not exist", alias)
	}
	_, err = d.setAliasTraffic(ctx, functionName, alias, version, "", state.Revision, 100)
	return err
}

func (d *Deployer) setAliasTraffic(ctx context.Context, functionName, alias, green, blue, revision string, greenPercent int) (aliasState, error) {
	input := &lambda.UpdateAliasInput{
		FunctionName:    aws.String(functionName),
		Name:            aws.String(alias),
		FunctionVersion: aws.String(green),
		RevisionId:      aws.String(revision),
		RoutingConfig:   &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{}},
	}
	if greenPercent < 100 {
		input.RoutingConfig.AdditionalVersionWeights[blue] = float64(100-greenPercent) / 100
	}
	if revision == "" {
		input.RevisionId = nil
	}

	return updateAliasWithRetry(ctx, d.lambda, input, green, blue, greenPercent, aliasRetrySleep)
}

func (d *Deployer) createGreenAlias(ctx context.Context, functionName, alias, version string) (aliasState, error) {
	out, err := d.lambda.CreateAlias(ctx, &lambda.CreateAliasInput{
		FunctionName:    aws.String(functionName),
		Name:            aws.String(alias),
		FunctionVersion: aws.String(version),
	})
	if err != nil {
		return aliasState{}, err
	}
	return aliasState{ARN: aws.ToString(out.AliasArn), Version: version, Revision: aws.ToString(out.RevisionId)}, nil
}

func (d *Deployer) rollbackAlias(functionName, alias, blue, green, revision string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if blue == "" || green == "" {
		return nil
	}
	// Keep this operation deliberately small and conditional: callers use the
	// alias revision to avoid reverting a newer deployment.
	_, err := d.setAliasTraffic(ctx, functionName, alias, blue, green, revision, 100)
	return err
}

func (d *Deployer) invokeHealth(ctx context.Context, functionName, version string, payload []byte, requireHTTPStatus bool) error {
	if len(payload) == 0 {
		payload = []byte(emptyHealthPayload)
	}
	// Invoke is synchronous and Lambda uses the function's configured timeout.
	// Do not introduce a shorter healthcheck-specific deadline: a cold VPC
	// start must be allowed to use the function timeout.
	out, err := d.lambda.Invoke(ctx, healthInvokeInput(functionName, version, payload))
	if err != nil {
		return fmt.Errorf("invoking green healthcheck: %w", err)
	}
	if out.FunctionError != nil && aws.ToString(out.FunctionError) != "" {
		var failure struct {
			ErrorType    string `json:"errorType"`
			ErrorMessage string `json:"errorMessage"`
		}
		if jsonErr := json.Unmarshal(out.Payload, &failure); jsonErr == nil && (failure.ErrorType != "" || failure.ErrorMessage != "") {
			return fmt.Errorf("green healthcheck failed for version %s: %s: %s", version, failure.ErrorType, failure.ErrorMessage)
		}
		return fmt.Errorf("green healthcheck failed for version %s: %s", version, aws.ToString(out.FunctionError))
	}
	if err := validateHealthResponse(out.Payload, requireHTTPStatus, version); err != nil {
		return err
	}
	return nil
}

// healthClientContext flags the invocation as a health check through
// ClientContext.Custom, base64-encoded as the Invoke API requires. Lambda only
// forwards ClientContext on synchronous invocations.
var healthClientContext = base64.StdEncoding.EncodeToString([]byte(`{"custom":{"isHealth":"true"}}`))

func healthInvokeInput(functionName, qualifier string, payload []byte) *lambda.InvokeInput {
	return &lambda.InvokeInput{
		FunctionName:   aws.String(functionName),
		Qualifier:      aws.String(qualifier),
		InvocationType: types.InvocationTypeRequestResponse,
		ClientContext:  aws.String(healthClientContext),
		Payload:        payload,
	}
}

func validateHealthResponse(payload []byte, requireHTTPStatus bool, version string) error {
	if !requireHTTPStatus {
		return nil
	}
	var response struct {
		StatusCode int `json:"statusCode"`
	}
	if err := json.Unmarshal(payload, &response); err != nil {
		return fmt.Errorf("green healthcheck returned invalid HTTP response for version %s: %w", version, err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("green healthcheck returned HTTP status %d for version %s", response.StatusCode, version)
	}
	return nil
}

func metricDimensions(functionName, alias, version string) []cloudwatchtypes.Dimension {
	return []cloudwatchtypes.Dimension{
		{Name: aws.String("FunctionName"), Value: aws.String(functionName)},
		{Name: aws.String("ExecutedVersion"), Value: aws.String(version)},
		{Name: aws.String("Resource"), Value: aws.String(functionName + ":" + alias)},
	}
}

func metricWindow(now time.Time, window, delay time.Duration) (start, end time.Time) {
	end = now.UTC().Add(-delay)
	return end.Add(-window), end
}

func (d *Deployer) metrics(ctx context.Context, functionName, alias, version string, window, delay time.Duration) (versionMetrics, error) {
	if d.cloudwatch == nil {
		return versionMetrics{}, nil
	}
	start, end := metricWindow(time.Now(), window, delay)
	period := int32(window / time.Second)
	if period < 60 {
		period = 60
	}
	dimensions := metricDimensions(functionName, alias, version)
	read := func(name string) (float64, int, error) {
		out, err := d.cloudwatch.GetMetricStatistics(ctx, &cloudwatch.GetMetricStatisticsInput{
			Namespace:  aws.String("AWS/Lambda"),
			MetricName: aws.String(name),
			Dimensions: dimensions,
			StartTime:  aws.Time(start),
			EndTime:    aws.Time(end),
			Period:     aws.Int32(period),
			Statistics: []cloudwatchtypes.Statistic{cloudwatchtypes.StatisticSum},
		})
		if err != nil {
			return 0, 0, err
		}
		var total float64
		for _, point := range out.Datapoints {
			if point.Sum != nil {
				total += *point.Sum
			}
		}
		return total, len(out.Datapoints), nil
	}
	errorsTotal, _, err := read("Errors")
	if err != nil {
		return versionMetrics{}, fmt.Errorf("reading Lambda Errors: %w", err)
	}
	invocations, invocationDatapoints, err := read("Invocations")
	if err != nil {
		return versionMetrics{}, fmt.Errorf("reading Lambda Invocations: %w", err)
	}
	return versionMetrics{Errors: errorsTotal, Invocations: invocations, InvocationDatapoints: invocationDatapoints}, nil
}

func rolloutFailed(metrics versionMetrics, cfg RolloutConfig, lowTraffic bool) bool {
	if lowTraffic {
		return metrics.Errors > 0
	}
	if metrics.InvocationDatapoints == 0 {
		return true
	}
	return safeRate(metrics) > cfg.ErrorRateThreshold
}

func (d *Deployer) deployBlueGreen(ctx context.Context, params DeployParams, created bool, functionArn string, cfg RolloutConfig) (*DeployResult, error) {
	logf := params.Logf
	before, err := d.getAlias(ctx, params.FunctionName, params.Alias)
	if err != nil {
		return nil, fmt.Errorf("reading alias: %w", err)
	}
	if len(before.Weights) > 0 {
		return nil, fmt.Errorf("alias %s has split traffic; resolve it before deploying", params.Alias)
	}
	if params.RolloutStrategy != "" && params.RolloutStrategy != RolloutStrategyDirect && params.RolloutStrategy != RolloutStrategyGradual && params.RolloutStrategy != RolloutStrategyCanary {
		return nil, fmt.Errorf("unsupported rollout strategy %q", params.RolloutStrategy)
	}
	// Read before any change: an alias keeps its provisioned concurrency when it
	// moves to green, so the config is rewritten only when the value differs.
	var currentProvisioned provisionedConcurrency
	if before.Version != "" && params.ProvisionedConcurrency != nil {
		currentProvisioned, err = readProvisionedConcurrency(ctx, d.lambda, params.FunctionName, params.Alias)
		if err != nil {
			return nil, err
		}
	}
	lowTraffic := false
	if before.Version != "" && params.RolloutStrategy != RolloutStrategyDirect && params.ProvisionedConcurrency == nil {
		baseline, err := d.metrics(ctx, params.FunctionName, params.Alias, before.Version, cfg.EvaluationWindow, cfg.MetricsDelay)
		if err != nil {
			return nil, fmt.Errorf("reading blue baseline: %w", err)
		}
		lowTraffic = baseline.InvocationDatapoints == 0 || baseline.Invocations < cfg.MinInvocations
		if lowTraffic && !params.HealthEnabled {
			return nil, fmt.Errorf("low-traffic rollout requires a healthcheck before publishing green")
		}
	}

	version, err := d.publishVersion(ctx, params.FunctionName)
	if err != nil {
		return nil, fmt.Errorf("publishing green version: %w", err)
	}
	logf("[blue-green] function=%s blue=v%s green=v%s health=%t", params.FunctionName, before.Version, version, params.HealthEnabled)
	// Run the preflight against the immutable version before any alias traffic.
	// This direct-version invocation intentionally stays out of the alias
	// Resource metric used by the canary.
	if params.HealthEnabled {
		if err := d.invokeHealth(ctx, params.FunctionName, version, params.HealthPayload, params.HealthResponseRequired); err != nil {
			return nil, err
		}
		logf("[blue-green] function=%s preflight=passed green=v%s", params.FunctionName, version)
	}
	result := &DeployResult{Version: version, Created: created, BlueVersion: before.Version, Strategy: string(RolloutStrategyGradual)}
	if before.Version == "" {
		result.Strategy = string(RolloutStrategyDirect)
		alias, err := d.createGreenAlias(ctx, params.FunctionName, params.Alias, version)
		if err != nil {
			return nil, fmt.Errorf("creating alias: %w", err)
		}
		if params.ProvisionedConcurrency != nil {
			if err := applyProvisionedConcurrency(ctx, d.lambda, logf, params.FunctionName, params.Alias, provisionedConcurrency{}, *params.ProvisionedConcurrency, provisionedPollSleep); err != nil {
				_ = d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, alias.Revision)
				return nil, err
			}
		}
		if err := d.checkAliasHealth(ctx, params, 3); err != nil {
			return nil, err
		}
		if err := d.finishAliasResources(ctx, params, functionArn, alias.ARN); err != nil {
			_ = d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, alias.Revision)
			return nil, err
		}
		return result, nil
	}
	if params.RolloutStrategy == RolloutStrategyDirect {
		return d.promoteDirect(ctx, params, result, before, currentProvisioned, version, functionArn)
	}
	// Provisioned concurrency cannot be safely split between versions in this
	// first implementation; validate the green version and flip directly.
	if params.ProvisionedConcurrency != nil {
		result.Strategy = string(RolloutStrategyDirect)
		alias, err := d.setAliasTraffic(ctx, params.FunctionName, params.Alias, version, before.Version, before.Revision, 100)
		if err != nil {
			return nil, fmt.Errorf("promoting provisioned-concurrency green: %w", err)
		}
		if err := applyProvisionedConcurrency(ctx, d.lambda, logf, params.FunctionName, params.Alias, currentProvisioned, *params.ProvisionedConcurrency, provisionedPollSleep); err != nil {
			_ = d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, alias.Revision)
			return nil, err
		}
		if err := d.checkAliasHealth(ctx, params, 3); err != nil {
			_ = d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, alias.Revision)
			return nil, err
		}
		if err := d.finishAliasResources(ctx, params, functionArn, alias.ARN); err != nil {
			_ = d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, alias.Revision)
			return nil, err
		}
		return result, nil
	}
	current := before
	rolledBack := false
	fail := func(cause error) (*DeployResult, error) {
		rollbackErr := d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, current.Revision)
		rolledBack = true
		result.RollbackReason = cause.Error()
		if rollbackErr != nil {
			return result, errors.Join(cause, fmt.Errorf("rollback: %w", rollbackErr))
		}
		return result, cause
	}
	defer func() {
		if ctx.Err() != nil && !rolledBack {
			_ = d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, current.Revision)
		}
	}()

	for _, percent := range cfg.Steps {
		if percent == 100 {
			break
		}
		updated, err := d.setAliasTraffic(ctx, params.FunctionName, params.Alias, version, before.Version, current.Revision, percent)
		if err != nil {
			return fail(fmt.Errorf("shifting alias to %d%% green: %w", percent, err))
		}
		current = updated
		logf("[blue-green] function=%s green=v%s blue=v%s traffic=%d%%/%d%%", params.FunctionName, version, before.Version, percent, 100-percent)
		if err := d.checkStepHealth(ctx, params, version); err != nil {
			return fail(err)
		}
		if err := d.waitAndCheck(ctx, params, version, cfg, lowTraffic); err != nil {
			return fail(err)
		}
	}

	updated, err := d.setAliasTraffic(ctx, params.FunctionName, params.Alias, version, before.Version, current.Revision, 100)
	if err != nil {
		return fail(fmt.Errorf("promoting green: %w", err))
	}
	current = updated
	logf("[blue-green] function=%s green=v%s blue=v%s traffic=100%%/0%%", params.FunctionName, version, before.Version)
	if err := d.checkStepHealth(ctx, params, version); err != nil {
		return fail(err)
	}
	if cfg.Bake > 0 {
		deadline := time.Now().Add(cfg.Bake)
		for time.Now().Before(deadline) {
			delay := cfg.Interval
			if remaining := time.Until(deadline); remaining < delay {
				delay = remaining
			}
			logf("[blue-green] function=%s bake=checking green=v%s wait=%s remaining=%s", params.FunctionName, version, formatDuration(delay), formatDuration(time.Until(deadline)))
			if err := d.waitAndCheckDelay(ctx, params, version, cfg, delay, lowTraffic); err != nil {
				return fail(err)
			}
			logf("[blue-green] function=%s bake=passed green=v%s remaining=%s", params.FunctionName, version, formatDuration(time.Until(deadline)))
		}
	}
	if err := d.finishAliasResources(ctx, params, functionArn, current.ARN); err != nil {
		return fail(err)
	}
	return result, nil
}

func (d *Deployer) promoteDirect(ctx context.Context, params DeployParams, result *DeployResult, before aliasState, currentProvisioned provisionedConcurrency, version, functionArn string) (*DeployResult, error) {
	result.Strategy = string(RolloutStrategyDirect)
	alias, err := d.setAliasTraffic(ctx, params.FunctionName, params.Alias, version, before.Version, before.Revision, 100)
	if err != nil {
		return nil, fmt.Errorf("direct green flip: %w", err)
	}
	if err := d.checkAliasHealth(ctx, params, 3); err != nil {
		return rollbackResult(result, err, d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, alias.Revision))
	}
	if params.ProvisionedConcurrency != nil {
		if err := applyProvisionedConcurrency(ctx, d.lambda, params.Logf, params.FunctionName, params.Alias, currentProvisioned, *params.ProvisionedConcurrency, provisionedPollSleep); err != nil {
			rollbackErr := d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, alias.Revision)
			return rollbackResult(result, err, rollbackErr)
		}
	}
	if err := d.finishAliasResources(ctx, params, functionArn, alias.ARN); err != nil {
		return rollbackResult(result, err, d.rollbackAlias(params.FunctionName, params.Alias, before.Version, version, alias.Revision))
	}
	params.Logf("[blue-green] function=%s strategy=direct green=100%%", params.FunctionName)
	return result, nil
}

func rollbackResult(result *DeployResult, cause, rollbackErr error) (*DeployResult, error) {
	result.RollbackReason = cause.Error()
	if rollbackErr != nil {
		return result, errors.Join(cause, fmt.Errorf("rollback: %w", rollbackErr))
	}
	return result, cause
}

func (d *Deployer) checkAliasHealth(ctx context.Context, params DeployParams, count int) error {
	if !params.HealthEnabled {
		return nil
	}
	for check := 1; check <= count; check++ {
		if err := d.invokeHealth(ctx, params.FunctionName, params.Alias, params.HealthPayload, params.HealthResponseRequired); err != nil {
			return err
		}
		params.Logf("[blue-green] function=%s alias-health=%d/%d live=%s", params.FunctionName, check, count, params.Alias)
	}
	return nil
}

func (d *Deployer) checkStepHealth(ctx context.Context, params DeployParams, version string) error {
	if !params.HealthEnabled {
		return nil
	}
	if err := d.checkAliasHealth(ctx, params, 1); err != nil {
		return err
	}
	if err := d.invokeHealth(ctx, params.FunctionName, version, params.HealthPayload, params.HealthResponseRequired); err != nil {
		return fmt.Errorf("green healthcheck: %w", err)
	}
	return nil
}

func (d *Deployer) waitAndCheck(ctx context.Context, params DeployParams, version string, cfg RolloutConfig, lowTraffic bool) error {
	return d.waitAndCheckDelay(ctx, params, version, cfg, cfg.Interval, lowTraffic)
}

func (d *Deployer) waitAndCheckDelay(ctx context.Context, params DeployParams, version string, cfg RolloutConfig, delay time.Duration, lowTraffic bool) error {
	params.Logf("[blue-green] function=%s check in %s (evaluation window=%s)", params.FunctionName, formatDuration(delay), formatDuration(cfg.EvaluationWindow))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	if params.HealthEnabled {
		// One alias healthcheck immediately after the traffic change, then one
		// each minute while real traffic supplies the canary signal.
		if err := d.checkAliasHealth(ctx, params, 1); err != nil {
			return err
		}
		ticker := time.NewTicker(healthCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				goto metrics
			case <-ticker.C:
				if err := d.checkAliasHealth(ctx, params, 1); err != nil {
					return err
				}
			}
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}

metrics:
	m, err := d.metrics(ctx, params.FunctionName, params.Alias, version, cfg.EvaluationWindow, cfg.MetricsDelay)
	if err != nil {
		return err
	}
	if rolloutFailed(m, cfg, lowTraffic) {
		rate := 0.0
		if m.Invocations > 0 {
			rate = m.Errors / m.Invocations
		}
		return fmt.Errorf("green error rate %.4f exceeded policy (errors=%.0f invocations=%.0f)", rate, m.Errors, m.Invocations)
	}
	params.Logf("[blue-green] function=%s green=v%s metrics errors=%.0f invocations=%.0f rate=%.4f", params.FunctionName, version, m.Errors, m.Invocations, safeRate(m))
	return nil
}

func formatDuration(value time.Duration) string {
	if value < 0 {
		value = 0
	}
	value = value.Round(time.Second)
	if value < time.Minute {
		return value.String()
	}
	minutes := value / time.Minute
	seconds := (value % time.Minute) / time.Second
	return fmt.Sprintf("%dm%02ds", minutes, seconds)
}

func safeRate(m versionMetrics) float64 {
	if m.Invocations == 0 {
		return 0
	}
	return m.Errors / m.Invocations
}

func (d *Deployer) finishAliasResources(ctx context.Context, params DeployParams, functionArn, aliasArn string) error {
	if len(params.Events) > 0 {
		if err := d.syncEvents(ctx, params.Logf, params.FunctionName, params.Alias, functionArn, aliasArn, params.Events); err != nil {
			return fmt.Errorf("syncing events: %w", err)
		}
	}
	if params.Destinations != nil {
		if err := d.syncDestinations(ctx, params.Logf, params.FunctionName, params.Alias, params.Destinations); err != nil {
			return fmt.Errorf("syncing destinations: %w", err)
		}
	}
	return nil
}

// framev2 HTTP handlers route the API Gateway request through their own
// router, which serves GET /.health. REST API (http) events use the v1 payload
// format and HTTP API (httpApi) events use v2.
const (
	engineHTTPHealthV1 = `{"resource":"/.health","path":"/.health","httpMethod":"GET","headers":{},"requestContext":{"resourcePath":"/.health","httpMethod":"GET","path":"/.health","requestId":"draft-deploy-health"},"body":"","isBase64Encoded":false}`
	engineHTTPHealthV2 = `{"version":"2.0","routeKey":"$default","rawPath":"/.health","rawQueryString":"","headers":{},"requestContext":{"http":{"method":"GET","path":"/.health","protocol":"HTTP/1.1","sourceIp":"127.0.0.1","userAgent":"draft-deploy"},"requestId":"draft-deploy-health","routeKey":"$default"},"body":"","isBase64Encoded":false}`
)

// emptyHealthPayload is sent when the handler detects the ping through
// ClientContext. It only has to decode into the handler's input type.
const emptyHealthPayload = `{}`

// healthPayload returns the event for a health invocation. Handlers detect the
// ping through ClientContext, except framev2 HTTP handlers, which answer a
// GET /.health request routed by their own router.
func healthPayload(events []map[string]any, engineHandler bool) []byte {
	if !engineHandler {
		return []byte(emptyHealthPayload)
	}
	for _, event := range events {
		for eventType := range event {
			switch eventType {
			case "http":
				return []byte(engineHTTPHealthV1)
			case "httpApi":
				return []byte(engineHTTPHealthV2)
			}
		}
	}
	return []byte(emptyHealthPayload)
}

// BuildHealthPayload returns the healthcheck payload for the configured event
// types and handler framework; engineHandler reports a framev2 engine handler.
func BuildHealthPayload(events []map[string]any, engineHandler bool) []byte {
	return healthPayload(events, engineHandler)
}
