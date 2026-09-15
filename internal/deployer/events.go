package deployer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/pkg/format"
)

type sqsEventConfig struct {
	ARN                   string `json:"arn"`
	BatchSize             int    `json:"batchSize"`
	MaximumBatchingWindow *int   `json:"maximumBatchingWindow,omitempty"`
	FunctionResponseType  string `json:"functionResponseType,omitempty"`
	MaximumConcurrency    *int   `json:"maximumConcurrency,omitempty"`
}

type kinesisEventConfig struct {
	ARN                   string `json:"arn"`
	StartingPosition      string `json:"startingPosition"`
	BatchSize             int    `json:"batchSize"`
	MaximumBatchingWindow *int   `json:"maximumBatchingWindow,omitempty"`
}

type eventBridgeEventConfig struct {
	Name     string         `json:"name"`
	EventBus string         `json:"eventBus,omitempty"`
	Pattern  map[string]any `json:"pattern"`
}

type scheduleEventConfig struct {
	Name  string         `json:"name"`
	Rate  string         `json:"rate"`
	Input map[string]any `json:"input,omitempty"`
}

func (d *Deployer) syncEvents(ctx context.Context, logf LogFunc, functionName, alias, functionArn, aliasArn string, events []map[string]any) error {
	logf("Syncing %d event source(s)...", len(events))

	desiredARNs := make(map[string]bool)
	desiredRuleNames := make(map[string]bool)

	for i, event := range events {
		for eventType, rawCfg := range event {
			cfgBytes, err := json.Marshal(rawCfg)
			if err != nil {
				return fmt.Errorf("marshaling event config: %w", err)
			}

			switch eventType {
			case "sqs":
				var cfg sqsEventConfig
				if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
					return fmt.Errorf("parsing SQS event config: %w", err)
				}

				logf("  SQS → %s", format.ShortARN(cfg.ARN))
				desiredARNs[cfg.ARN] = true

				if err := d.syncSQSEvent(ctx, functionName, alias, cfg); err != nil {
					return fmt.Errorf("syncing SQS event %d: %w", i, err)
				}

			case "kinesis":
				var cfg kinesisEventConfig
				if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
					return fmt.Errorf("parsing Kinesis event config: %w", err)
				}

				logf("  Kinesis → %s", format.ShortARN(cfg.ARN))
				desiredARNs[cfg.ARN] = true

				if err := d.syncKinesisEvent(ctx, functionName, alias, cfg); err != nil {
					return fmt.Errorf("syncing Kinesis event %d: %w", i, err)
				}

			case "eventBridge":
				var cfg eventBridgeEventConfig
				if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
					return fmt.Errorf("parsing EventBridge event config: %w", err)
				}

				ruleName := fmt.Sprintf("%s-eb-%s", functionName, cfg.Name)
				logf("  EventBridge → %s", ruleName)
				desiredRuleNames[ruleName] = true

				if err := d.syncEventBridgeRule(ctx, ruleName, aliasArn, functionName, alias, cfg); err != nil {
					return fmt.Errorf("syncing EventBridge event %q: %w", cfg.Name, err)
				}

			case "schedule":
				var cfg scheduleEventConfig
				if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
					return fmt.Errorf("parsing Schedule event config: %w", err)
				}

				ruleName := fmt.Sprintf("%s-schedule-%s", functionName, cfg.Name)
				logf("  Schedule [%s] → %s", cfg.Name, cfg.Rate)
				desiredRuleNames[ruleName] = true

				if err := d.syncScheduleRule(ctx, ruleName, aliasArn, functionName, alias, cfg); err != nil {
					return fmt.Errorf("syncing Schedule event %q: %w", cfg.Name, err)
				}

			default:
				logf("  Skipping unknown event type: %s", eventType)
			}
		}
	}

	if err := d.removeStaleEventSourceMappings(ctx, logf, functionName, alias, desiredARNs); err != nil {
		return fmt.Errorf("removing stale event source mappings: %w", err)
	}

	if len(desiredRuleNames) > 0 {
		if err := d.removeStaleEventBridgeRules(ctx, logf, functionName, alias, desiredRuleNames); err != nil {
			return fmt.Errorf("removing stale event bridge rules: %w", err)
		}
	}

	return nil
}

func (d *Deployer) syncSQSEvent(ctx context.Context, functionName, alias string, cfg sqsEventConfig) error {
	qualifiedName := functionName + ":" + alias

	existing, err := d.lambda.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{
		FunctionName:   aws.String(qualifiedName),
		EventSourceArn: aws.String(cfg.ARN),
	})
	if err != nil {
		return fmt.Errorf("listing ESMs: %w", err)
	}

	batchSize := int32(cfg.BatchSize)
	if batchSize == 0 {
		batchSize = 10
	}

	var responseTypes []types.FunctionResponseType
	if cfg.FunctionResponseType != "" {
		responseTypes = []types.FunctionResponseType{types.FunctionResponseType(cfg.FunctionResponseType)}
	}

	var scalingConfig *types.ScalingConfig
	if cfg.MaximumConcurrency != nil {
		scalingConfig = &types.ScalingConfig{
			MaximumConcurrency: aws.Int32(int32(*cfg.MaximumConcurrency)),
		}
	}

	if len(existing.EventSourceMappings) > 0 {
		esm := existing.EventSourceMappings[0]

		input := &lambda.UpdateEventSourceMappingInput{
			UUID:                  esm.UUID,
			FunctionName:          aws.String(qualifiedName),
			BatchSize:             aws.Int32(batchSize),
			FunctionResponseTypes: responseTypes,
			ScalingConfig:         scalingConfig,
		}

		if cfg.MaximumBatchingWindow != nil {
			input.MaximumBatchingWindowInSeconds = aws.Int32(int32(*cfg.MaximumBatchingWindow))
		}

		_, err = d.lambda.UpdateEventSourceMapping(ctx, input)

		return err
	}

	input := &lambda.CreateEventSourceMappingInput{
		EventSourceArn:        aws.String(cfg.ARN),
		FunctionName:          aws.String(qualifiedName),
		BatchSize:             aws.Int32(batchSize),
		Enabled:               aws.Bool(true),
		FunctionResponseTypes: responseTypes,
		ScalingConfig:         scalingConfig,
	}

	if cfg.MaximumBatchingWindow != nil {
		input.MaximumBatchingWindowInSeconds = aws.Int32(int32(*cfg.MaximumBatchingWindow))
	}

	_, err = d.lambda.CreateEventSourceMapping(ctx, input)

	return err
}

func (d *Deployer) syncKinesisEvent(ctx context.Context, functionName, alias string, cfg kinesisEventConfig) error {
	qualifiedName := functionName + ":" + alias

	existing, err := d.lambda.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{
		FunctionName:   aws.String(qualifiedName),
		EventSourceArn: aws.String(cfg.ARN),
	})
	if err != nil {
		return fmt.Errorf("listing ESMs: %w", err)
	}

	batchSize := int32(cfg.BatchSize)
	if batchSize == 0 {
		batchSize = 100
	}

	startingPosition := cfg.StartingPosition
	if startingPosition == "" {
		startingPosition = "LATEST"
	}

	if len(existing.EventSourceMappings) > 0 {
		esm := existing.EventSourceMappings[0]

		input := &lambda.UpdateEventSourceMappingInput{
			UUID:         esm.UUID,
			FunctionName: aws.String(qualifiedName),
			BatchSize:    aws.Int32(batchSize),
		}

		if cfg.MaximumBatchingWindow != nil {
			input.MaximumBatchingWindowInSeconds = aws.Int32(int32(*cfg.MaximumBatchingWindow))
		}

		_, err = d.lambda.UpdateEventSourceMapping(ctx, input)

		return err
	}

	input := &lambda.CreateEventSourceMappingInput{
		EventSourceArn:   aws.String(cfg.ARN),
		FunctionName:     aws.String(qualifiedName),
		BatchSize:        aws.Int32(batchSize),
		StartingPosition: types.EventSourcePosition(startingPosition),
		Enabled:          aws.Bool(true),
	}

	if cfg.MaximumBatchingWindow != nil {
		input.MaximumBatchingWindowInSeconds = aws.Int32(int32(*cfg.MaximumBatchingWindow))
	}

	_, err = d.lambda.CreateEventSourceMapping(ctx, input)

	return err
}

func (d *Deployer) syncEventBridgeRule(ctx context.Context, ruleName, aliasArn, functionName, alias string, cfg eventBridgeEventConfig) error {
	patternJSON, err := json.Marshal(cfg.Pattern)
	if err != nil {
		return fmt.Errorf("marshaling event pattern: %w", err)
	}

	putRuleInput := &eventbridge.PutRuleInput{
		Name:         aws.String(ruleName),
		EventPattern: aws.String(string(patternJSON)),
		State:        ebtypes.RuleStateEnabled,
	}

	if cfg.EventBus != "" {
		putRuleInput.EventBusName = aws.String(cfg.EventBus)
	}

	ruleOutput, err := d.eventbridge.PutRule(ctx, putRuleInput)
	if err != nil {
		return fmt.Errorf("putting rule: %w", err)
	}

	targetID := fmt.Sprintf("%s-target", ruleName)

	putTargetsInput := &eventbridge.PutTargetsInput{
		Rule: aws.String(ruleName),
		Targets: []ebtypes.Target{{
			Id:  aws.String(targetID),
			Arn: aws.String(aliasArn),
		}},
	}

	if cfg.EventBus != "" {
		putTargetsInput.EventBusName = aws.String(cfg.EventBus)
	}

	_, err = d.eventbridge.PutTargets(ctx, putTargetsInput)
	if err != nil {
		return fmt.Errorf("putting targets: %w", err)
	}

	return d.ensureLambdaPermission(ctx, functionName, alias, ruleName, aws.ToString(ruleOutput.RuleArn))
}

func (d *Deployer) syncScheduleRule(ctx context.Context, ruleName, aliasArn, functionName, alias string, cfg scheduleEventConfig) error {
	putRuleInput := &eventbridge.PutRuleInput{
		Name:               aws.String(ruleName),
		ScheduleExpression: aws.String(cfg.Rate),
		State:              ebtypes.RuleStateEnabled,
	}

	ruleOutput, err := d.eventbridge.PutRule(ctx, putRuleInput)
	if err != nil {
		return fmt.Errorf("putting rule: %w", err)
	}

	targetID := fmt.Sprintf("%s-target", ruleName)

	target := ebtypes.Target{
		Id:  aws.String(targetID),
		Arn: aws.String(aliasArn),
	}

	if cfg.Input != nil {
		inputJSON, err := json.Marshal(cfg.Input)
		if err != nil {
			return fmt.Errorf("marshaling schedule input: %w", err)
		}

		target.Input = aws.String(string(inputJSON))
	}

	_, err = d.eventbridge.PutTargets(ctx, &eventbridge.PutTargetsInput{
		Rule:    aws.String(ruleName),
		Targets: []ebtypes.Target{target},
	})
	if err != nil {
		return fmt.Errorf("putting targets: %w", err)
	}

	return d.ensureLambdaPermission(ctx, functionName, alias, ruleName, aws.ToString(ruleOutput.RuleArn))
}

func (d *Deployer) ensureLambdaPermission(ctx context.Context, functionName, alias, ruleName, ruleArn string) error {
	statementID := fmt.Sprintf("eb-%s", ruleName)

	_, err := d.lambda.AddPermission(ctx, &lambda.AddPermissionInput{
		FunctionName: aws.String(functionName),
		Qualifier:    aws.String(alias),
		StatementId:  aws.String(statementID),
		Action:       aws.String("lambda:InvokeFunction"),
		Principal:    aws.String("events.amazonaws.com"),
		SourceArn:    aws.String(ruleArn),
	})

	if err != nil {
		var conflict *types.ResourceConflictException
		if errors.As(err, &conflict) {
			return nil
		}

		return fmt.Errorf("adding permission: %w", err)
	}

	return nil
}

func (d *Deployer) removeStaleEventBridgeRules(ctx context.Context, logf LogFunc, functionName, alias string, desiredRuleNames map[string]bool) error {
	policyOutput, err := d.lambda.GetPolicy(ctx, &lambda.GetPolicyInput{
		FunctionName: aws.String(functionName),
		Qualifier:    aws.String(alias),
	})
	if err != nil {
		var notFound *types.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return nil
		}

		return fmt.Errorf("getting function policy: %w", err)
	}

	var policy struct {
		Statement []struct {
			Sid       string `json:"Sid"`
			Condition struct {
				ArnLike map[string]string `json:"ArnLike"`
			} `json:"Condition"`
		} `json:"Statement"`
	}

	if err := json.Unmarshal([]byte(aws.ToString(policyOutput.Policy)), &policy); err != nil {
		return fmt.Errorf("parsing function policy: %w", err)
	}

	for _, stmt := range policy.Statement {
		if !strings.HasPrefix(stmt.Sid, "eb-") {
			continue
		}

		ruleName := strings.TrimPrefix(stmt.Sid, "eb-")
		if desiredRuleNames[ruleName] {
			continue
		}

		sourceArn := stmt.Condition.ArnLike["AWS:SourceArn"]
		eventBusName := eventBusFromRuleArn(sourceArn)

		logf("  Removing stale rule: %s", ruleName)

		listInput := &eventbridge.ListTargetsByRuleInput{
			Rule:         aws.String(ruleName),
			EventBusName: eventBusName,
		}

		targets, err := d.eventbridge.ListTargetsByRule(ctx, listInput)
		if err != nil {
			return fmt.Errorf("listing targets for rule %s: %w", ruleName, err)
		}

		if len(targets.Targets) > 0 {
			var ids []string
			for _, t := range targets.Targets {
				ids = append(ids, aws.ToString(t.Id))
			}

			_, err = d.eventbridge.RemoveTargets(ctx, &eventbridge.RemoveTargetsInput{
				Rule:         aws.String(ruleName),
				EventBusName: eventBusName,
				Ids:          ids,
			})
			if err != nil {
				return fmt.Errorf("removing targets for rule %s: %w", ruleName, err)
			}
		}

		_, err = d.eventbridge.DeleteRule(ctx, &eventbridge.DeleteRuleInput{
			Name:         aws.String(ruleName),
			EventBusName: eventBusName,
		})
		if err != nil {
			return fmt.Errorf("deleting rule %s: %w", ruleName, err)
		}

		_, err = d.lambda.RemovePermission(ctx, &lambda.RemovePermissionInput{
			FunctionName: aws.String(functionName),
			Qualifier:    aws.String(alias),
			StatementId:  aws.String(stmt.Sid),
		})
		if err != nil {
			var notFound *types.ResourceNotFoundException
			if !errors.As(err, &notFound) {
				return fmt.Errorf("removing permission for rule %s: %w", ruleName, err)
			}
		}
	}

	return nil
}

// eventBusFromRuleArn extracts the event bus name from an EventBridge rule ARN.
// Default bus: arn:aws:events:region:account:rule/rule-name → nil
// Custom bus:  arn:aws:events:region:account:rule/bus-name/rule-name → "bus-name"
func eventBusFromRuleArn(arn string) *string {
	parts := strings.SplitN(arn, ":rule/", 2)
	if len(parts) != 2 {
		return nil
	}

	if idx := strings.LastIndex(parts[1], "/"); idx != -1 {
		bus := parts[1][:idx]
		return aws.String(bus)
	}

	return nil
}

func (d *Deployer) removeStaleEventSourceMappings(ctx context.Context, logf LogFunc, functionName, alias string, desiredARNs map[string]bool) error {
	qualifiedName := functionName + ":" + alias

	existing, err := d.lambda.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{
		FunctionName: aws.String(qualifiedName),
	})
	if err != nil {
		return fmt.Errorf("listing event source mappings: %w", err)
	}

	for _, esm := range existing.EventSourceMappings {
		arn := aws.ToString(esm.EventSourceArn)
		if desiredARNs[arn] {
			continue
		}

		logf("  Removing stale event source: %s", format.ShortARN(arn))

		_, err := d.lambda.DeleteEventSourceMapping(ctx, &lambda.DeleteEventSourceMappingInput{
			UUID: esm.UUID,
		})
		if err != nil {
			return fmt.Errorf("deleting event source mapping %s: %w", aws.ToString(esm.UUID), err)
		}
	}

	return nil
}
