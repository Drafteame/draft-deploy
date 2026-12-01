//go:build regression

package regression

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

func seedLive(version int) func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
	return func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
		seedFunction(t, l, e, fnName, []byte("zip-v1"), version, "live")
	}
}

// busyBlue makes the blue (version 1) look like it has enough traffic that no
// healthcheck is required, and gives green (version 2) the given metrics.
func busyBlue(e *awsEndpoint, greenErrors, greenInvocations float64) {
	e.metrics["Invocations:1"] = 1000
	e.metrics["Errors:1"] = 0
	e.metrics["Invocations:2"] = greenInvocations
	e.metrics["Errors:2"] = greenErrors
}

const (
	sqsARN   = "arn:aws:sqs:us-east-1:123456789012:orders"
	staleSQS = "arn:aws:sqs:us-east-1:123456789012:retired"
	kinARN   = "arn:aws:kinesis:us-east-1:123456789012:stream/clicks"
)

// defaultPolicy uses DefaultRolloutConfig() as main ships it (steps, error-rate
// threshold 0.75%, MinInvocations 50, evaluation window, metrics delay) and
// shortens ONLY the two durations the deployer actually sleeps on.
func defaultPolicy(p *deployer.DeployParams) {
	cfg := deployer.DefaultRolloutConfig()
	cfg.Interval = 20 * time.Millisecond
	cfg.Bake = 0
	p.RolloutPolicy = &cfg
	p.HealthEnabled = false
}

// defaultThresholdCase: blue has blueInv invocations, green errors/invocations.
func defaultThresholdCase(name string, blueInv, greenErrors, greenInv float64, health bool) scenario {
	return scenario{
		name: name,
		seed: seedLive(1),
		setup: func(p *deployer.DeployParams, e *awsEndpoint) {
			defaultPolicy(p)
			p.HealthEnabled = health
			e.metrics["Invocations:1"] = blueInv
			e.metrics["Invocations:2"] = greenInv
			e.metrics["Errors:2"] = greenErrors
		},
	}
}

func init() {
	scenarios = append(scenarios,
		// 3/400 is exactly the 0.75% default threshold: not above it, so it passes.
		defaultThresholdCase("default-policy-error-rate-exactly-at-threshold-passes", 1000, 3, 400, false),
		// 31/4000 = 0.775%: just above, rolls back.
		defaultThresholdCase("default-policy-error-rate-just-above-threshold-rolls-back", 1000, 31, 4000, false),
		// 5/500 = 1%: above the default, below the 2% a mutated default would use.
		defaultThresholdCase("default-policy-error-rate-one-percent-rolls-back", 1000, 5, 500, false),
		// 7/1000 = 0.7%: under the default threshold.
		defaultThresholdCase("default-policy-error-rate-just-below-threshold-passes", 1000, 7, 1000, false),
		// Blue at exactly MinInvocations (50) is NOT low traffic: no healthcheck needed.
		defaultThresholdCase("default-policy-blue-exactly-min-invocations-is-not-low-traffic", 50, 0, 500, false),
		// One below: low traffic, and without a healthcheck the deploy is refused.
		defaultThresholdCase("default-policy-blue-below-min-invocations-needs-healthcheck", 49, 0, 500, false),
		// One below with a healthcheck: runs as low traffic and passes.
		defaultThresholdCase("default-policy-blue-below-min-invocations-with-healthcheck-passes", 49, 0, 500, true),
	)
	scenarios = append(scenarios, []scenario{
		{
			name: "events-sync-all-types-updates-and-removes-stale",
			seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
				seedLive(1)(t, l, e)
				qn := fnName + ":live"
				e.seedESM(qn, sqsARN)   // exists -> update path
				e.seedESM(qn, staleSQS) // not desired -> deleted
				e.seedRule(fnName, "live", fnName+"-eb-old", "arn:aws:events:us-east-1:123456789012:rule/audit-bus/"+fnName+"-eb-old")
				e.seedRule(fnName, "live", fnName+"-schedule-nightly", "arn:aws:events:us-east-1:123456789012:rule/"+fnName+"-schedule-nightly") // desired, permission exists -> 409 ignored
			},
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
				p.Events = []map[string]any{
					{"sqs": map[string]any{"arn": sqsARN, "batchSize": 5, "maximumBatchingWindow": 10, "functionResponseType": "ReportBatchItemFailures", "maximumConcurrency": 4}},
					{"kinesis": map[string]any{"arn": kinARN, "startingPosition": "LATEST", "batchSize": 100, "maximumBatchingWindow": 5}},
					{"eventBridge": map[string]any{"name": "orders", "pattern": map[string]any{"source": []string{"orders"}}}},
					{"eventBridge": map[string]any{"name": "billing", "eventBus": "billing-bus", "pattern": map[string]any{"detail-type": []string{"invoice"}}}},
					{"schedule": map[string]any{"name": "nightly", "rate": "rate(1 day)", "input": map[string]any{"job": "cleanup"}}},
					{"schedule": map[string]any{"name": "hourly", "rate": "rate(1 hour)"}},
					{"cron": map[string]any{"x": 1}},
				}
			},
		},
		{
			name: "events-new-function-creates-mappings",
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.Events = []map[string]any{
					{"sqs": map[string]any{"arn": sqsARN}},
					{"kinesis": map[string]any{"arn": kinARN, "startingPosition": "TRIM_HORIZON"}},
				}
			},
		},
		{
			name: "vpc-and-layers-on-new-function",
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.VPC = &config.VPCConfig{SecurityGroupIDs: []string{"sg-1", "sg-2"}, SubnetIDs: []string{"subnet-a", "subnet-b"}}
				p.Layers = []string{"arn:aws:lambda:us-east-1:123456789012:layer:shared:3"}
				p.Architecture = "x86_64"
			},
		},
		{
			name: "vpc-and-layers-on-existing-function",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
				p.VPC = &config.VPCConfig{SecurityGroupIDs: []string{"sg-1"}, SubnetIDs: []string{"subnet-a"}}
				p.Layers = []string{"arn:aws:lambda:us-east-1:123456789012:layer:shared:4"}
				p.Architecture = "x86_64"
			},
		},
		{
			name: "code-only-change-same-config",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
			},
		},
		{
			name: "gradual-with-traffic-bake-and-metrics-passes",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				busyBlue(e, 0, 500)
				p.HealthEnabled = false
				// Bake == Interval: exactly one bake iteration, so the sequence is deterministic.
				p.RolloutPolicy.Bake = p.RolloutPolicy.Interval
				p.RolloutPolicy.EvaluationWindow = 90 * time.Second
				p.RolloutPolicy.MetricsDelay = 5 * time.Millisecond
			},
		},
		{
			name: "error-rate-above-threshold-rolls-back",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				busyBlue(e, 50, 500) // 10% > 1%
				p.HealthEnabled = false
			},
		},
		{
			name: "error-rate-just-under-threshold-passes",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				busyBlue(e, 4, 500) // 0.8% < 1%
				p.HealthEnabled = false
			},
		},
		{
			name: "green-without-datapoints-fails-when-blue-is-busy",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				e.metrics["Invocations:1"] = 1000
				p.HealthEnabled = false
			},
		},
		{
			name: "low-traffic-green-with-errors-rolls-back",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				e.metrics["Errors:2"] = 1 // blue has no datapoints: low traffic
			},
		},
		{
			name: "low-traffic-without-healthcheck-is-refused",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.HealthEnabled = false
			},
		},
		{
			name: "split-alias-blocks-deploy",
			seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
				seedSplitAlias(t, l, e)
			},
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {},
		},
		{
			name: "force-resolve-split-alias-then-deploys",
			seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
				seedSplitAlias(t, l, e)
			},
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.ForceResolveTo = "2"
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
			},
		},
		{
			name: "alias-update-throttled-before-apply-retries",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
				e.throttle("UpdateAlias", 1, false)
			},
		},
		{
			name: "alias-update-throttled-after-apply-is-accepted",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
				e.throttle("UpdateAlias", 1, true)
			},
		},
		{
			name: "get-function-throttled-while-waiting-retries",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
				e.throttle("GetFunction", 2, false)
			},
		},
		{
			name: "http-healthcheck-payload-and-status-required",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthPayload = deployer.BuildHealthPayload([]map[string]any{{"httpApi": map[string]any{"method": "GET"}}}, true)
				p.HealthResponseRequired = true
			},
		},
		{
			name: "http-healthcheck-bad-status-rolls-back",
			seed: seedLive(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthPayload = deployer.BuildHealthPayload([]map[string]any{{"http": map[string]any{"path": "/x"}}}, true)
				p.HealthResponseRequired = true
				e.badStatus["live"] = true
			},
		},
		{
			name: "provisioned-concurrency-unchanged-keeps-config",
			seed: seedProvisioned(2),
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				pc := 2
				p.ProvisionedConcurrency = &pc
			},
		},
		{
			name: "provisioned-concurrency-changed-on-existing-alias",
			seed: seedProvisioned(1),
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				pc := 3
				p.ProvisionedConcurrency = &pc
				p.RolloutStrategy = deployer.RolloutStrategyDirect
			},
		},
		{
			name: "provisioned-concurrency-removed-when-not-desired",
			seed: seedProvisioned(1),
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
			},
		},
		{
			name: "provisioned-concurrency-on-new-function",
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				pc := 1
				p.ProvisionedConcurrency = &pc
			},
		},
		{
			name: "provisioned-concurrency-weighted-alias-conflict-retries",
			seed: seedProvisioned(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				pc := 3
				p.ProvisionedConcurrency = &pc
				e.reject("PutProvisionedConcurrencyConfig", 1, &types.InvalidParameterValueException{Message: aws.String("Alias with weights can not be configured with provisioned concurrency")})
			},
		},
		{
			name: "provisioned-concurrency-put-fails-rolls-back-alias",
			seed: seedProvisioned(1),
			setup: func(p *deployer.DeployParams, e *awsEndpoint) {
				pc := 3
				p.ProvisionedConcurrency = &pc
				e.reject("PutProvisionedConcurrencyConfig", 1, &types.ServiceException{Message: aws.String("boom")})
			},
		},
		{
			name: "role-change-is-blocked-before-deploy",
			seed: seedLive(1),
			preflight: func(ctx context.Context, d *deployer.Deployer) (string, bool) {
				return roleCheck(ctx, d, "arn:aws:iam::123456789012:role/other")
			},
		},
		{
			name: "role-preflight-passes-for-same-role",
			seed: seedLive(1),
			preflight: func(ctx context.Context, d *deployer.Deployer) (string, bool) {
				return roleCheck(ctx, d, testRole)
			},
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
			},
		},
		{
			name: "role-preflight-blocks-split-alias",
			seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) { seedSplitAlias(t, l, e) },
			preflight: func(ctx context.Context, d *deployer.Deployer) (string, bool) {
				return roleCheck(ctx, d, testRole)
			},
		},
		{
			name: "role-preflight-new-function-has-nothing-to-check",
			preflight: func(ctx context.Context, d *deployer.Deployer) (string, bool) {
				return roleCheck(ctx, d, testRole)
			},
			setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
				p.RolloutStrategy = deployer.RolloutStrategyDirect
				p.HealthEnabled = false
			},
		},
	}...)
}

func seedProvisioned(n int32) func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
	return func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
		seedLive(1)(t, l, e)
		if _, err := l.PutProvisionedConcurrencyConfig(context.Background(), &lambda.PutProvisionedConcurrencyConfigInput{
			FunctionName: aws.String(fnName), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(n),
		}); err != nil {
			t.Fatalf("seed provisioned concurrency: %v", err)
		}
	}
}

func roleCheck(ctx context.Context, d *deployer.Deployer, desiredRole string) (string, bool) {
	obs, err := d.ObserveRole(ctx, fnName, "live")
	if err != nil {
		return "observe error: " + err.Error(), false
	}
	if err := deployer.CheckRoleCompatibility(config.ResolvedFunction{AWSName: fnName, Alias: "live", Role: desiredRole}, obs); err != nil {
		return "incompatible: " + err.Error(), false
	}
	return fmt.Sprintf("compatible: %+v", obs), true
}

// seedSplitAlias leaves "live" splitting traffic 50/50 between versions 1 and 2.
func seedSplitAlias(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
	t.Helper()
	seedFunction(t, l, e, fnName, []byte("zip-v1"), 2, "live")
	_, err := l.UpdateAlias(context.Background(), &lambda.UpdateAliasInput{
		FunctionName: aws.String(fnName), Name: aws.String("live"), FunctionVersion: aws.String("2"),
		RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"1": 0.5}},
	})
	if err != nil {
		t.Fatalf("seed split alias: %v", err)
	}
}
