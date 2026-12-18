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

	"github.com/Drafteame/draft-deploy/internal/pkg/eventrule"
	"github.com/Drafteame/draft-deploy/internal/pkg/format"
)

// eventBridgeAPI is the part of EventBridge the deployer uses (*eventbridge.Client satisfies it).
type eventBridgeAPI interface {
	PutRule(ctx context.Context, in *eventbridge.PutRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error)
	DescribeRule(ctx context.Context, in *eventbridge.DescribeRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error)
	PutTargets(ctx context.Context, in *eventbridge.PutTargetsInput, opts ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error)
	ListTargetsByRule(ctx context.Context, in *eventbridge.ListTargetsByRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error)
	RemoveTargets(ctx context.Context, in *eventbridge.RemoveTargetsInput, opts ...func(*eventbridge.Options)) (*eventbridge.RemoveTargetsOutput, error)
	DeleteRule(ctx context.Context, in *eventbridge.DeleteRuleInput, opts ...func(*eventbridge.Options)) (*eventbridge.DeleteRuleOutput, error)
}

type sqsEventConfig struct {
	ARN                   string `json:"arn"`
	BatchSize             int    `json:"batchSize"`
	MaximumBatchingWindow *int   `json:"maximumBatchingWindow,omitempty"`
	FunctionResponseType  string `json:"functionResponseType,omitempty"`
	MaximumConcurrency    *int   `json:"maximumConcurrency,omitempty"`
	Enabled               *bool  `json:"enabled,omitempty"`
}

type kinesisEventConfig struct {
	ARN                   string `json:"arn"`
	StartingPosition      string `json:"startingPosition"`
	BatchSize             int    `json:"batchSize"`
	MaximumBatchingWindow *int   `json:"maximumBatchingWindow,omitempty"`
	Enabled               *bool  `json:"enabled,omitempty"`
}

type eventBridgeEventConfig struct {
	Name     string         `json:"name"`
	RuleName string         `json:"ruleName,omitempty"`
	EventBus string         `json:"eventBus,omitempty"`
	Pattern  map[string]any `json:"pattern"`
	Enabled  *bool          `json:"enabled,omitempty"`
}

type scheduleEventConfig struct {
	Name     string         `json:"name"`
	RuleName string         `json:"ruleName,omitempty"`
	Rate     string         `json:"rate"`
	Input    map[string]any `json:"input,omitempty"`
	Enabled  *bool          `json:"enabled,omitempty"`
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

				if err := d.syncSQSEvent(ctx, logf, functionName, alias, cfg); err != nil {
					return fmt.Errorf("syncing SQS event %d: %w", i, err)
				}

			case "kinesis":
				var cfg kinesisEventConfig
				if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
					return fmt.Errorf("parsing Kinesis event config: %w", err)
				}

				logf("  Kinesis → %s", format.ShortARN(cfg.ARN))
				desiredARNs[cfg.ARN] = true

				if err := d.syncKinesisEvent(ctx, logf, functionName, alias, cfg); err != nil {
					return fmt.Errorf("syncing Kinesis event %d: %w", i, err)
				}

			case "eventBridge":
				var cfg eventBridgeEventConfig
				if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
					return fmt.Errorf("parsing EventBridge event config: %w", err)
				}

				if err := eventrule.ValidateExplicit(cfg.RuleName); err != nil {
					return fmt.Errorf("EventBridge event %q: %w", cfg.Name, err)
				}

				ruleName := eventrule.EventBridgeName(functionName, cfg.Name, cfg.RuleName)
				logf("  EventBridge → %s", ruleName)
				desiredRuleNames[ruleName] = true

				if err := d.syncEventBridgeRule(ctx, logf, ruleName, aliasArn, functionName, alias, cfg); err != nil {
					return fmt.Errorf("syncing EventBridge event %q: %w", cfg.Name, err)
				}

			case "schedule":
				var cfg scheduleEventConfig
				if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
					return fmt.Errorf("parsing Schedule event config: %w", err)
				}

				if err := eventrule.ValidateExplicit(cfg.RuleName); err != nil {
					return fmt.Errorf("Schedule event %q: %w", cfg.Name, err)
				}

				ruleName := eventrule.ScheduleName(functionName, cfg.Name, cfg.RuleName)
				logf("  Schedule [%s] → %s (%s)", cfg.Name, cfg.Rate, ruleName)
				desiredRuleNames[ruleName] = true

				if err := d.syncScheduleRule(ctx, logf, ruleName, aliasArn, functionName, alias, cfg); err != nil {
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

func (d *Deployer) syncSQSEvent(ctx context.Context, logf LogFunc, functionName, alias string, cfg sqsEventConfig) error {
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
		warnMappingDisabled(logf, cfg.ARN, esm, cfg.Enabled)

		input := &lambda.UpdateEventSourceMappingInput{
			UUID:                  esm.UUID,
			Enabled:               cfg.Enabled,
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
		Enabled:               aws.Bool(eventrule.EnabledOnCreate(cfg.Enabled)),
		FunctionResponseTypes: responseTypes,
		ScalingConfig:         scalingConfig,
	}

	if cfg.MaximumBatchingWindow != nil {
		input.MaximumBatchingWindowInSeconds = aws.Int32(int32(*cfg.MaximumBatchingWindow))
	}

	_, err = d.lambda.CreateEventSourceMapping(ctx, input)

	return err
}

func (d *Deployer) syncKinesisEvent(ctx context.Context, logf LogFunc, functionName, alias string, cfg kinesisEventConfig) error {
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
		warnMappingDisabled(logf, cfg.ARN, esm, cfg.Enabled)

		input := &lambda.UpdateEventSourceMappingInput{
			UUID:         esm.UUID,
			Enabled:      cfg.Enabled,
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
		Enabled:          aws.Bool(eventrule.EnabledOnCreate(cfg.Enabled)),
	}

	if cfg.MaximumBatchingWindow != nil {
		input.MaximumBatchingWindowInSeconds = aws.Int32(int32(*cfg.MaximumBatchingWindow))
	}

	_, err = d.lambda.CreateEventSourceMapping(ctx, input)

	return err
}

// setRuleState sets the State of put. An explicit state from the config is sent as it is.
// Without one: ENABLED for a rule that does not exist yet, the state it has for one that does,
// so a rule someone disabled stays disabled, with a warning.
func (d *Deployer) setRuleState(ctx context.Context, logf LogFunc, put *eventbridge.PutRuleInput, bus string, enabled *bool) error {
	if enabled != nil {
		put.State = eventrule.RuleState(*enabled)

		return nil
	}

	put.State = ebtypes.RuleStateEnabled

	in := &eventbridge.DescribeRuleInput{Name: put.Name}
	if bus != "" {
		in.EventBusName = aws.String(bus)
	}

	r, err := d.eventbridge.DescribeRule(ctx, in)
	if err != nil {
		var nf *ebtypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return nil
		}

		return fmt.Errorf("describing rule: %w", err)
	}

	if r.State != "" {
		put.State = r.State
	}

	if r.State == ebtypes.RuleStateDisabled {
		logf("  warning: rule %s is DISABLED in AWS and stays disabled: its event sets no enabled state", aws.ToString(put.Name))
	}

	return nil
}

// warnMappingDisabled: an update without an explicit state does not send Enabled, so a mapping
// someone disabled stays disabled.
func warnMappingDisabled(logf LogFunc, arn string, m types.EventSourceMappingConfiguration, enabled *bool) {
	if enabled != nil {
		return
	}

	if st := aws.ToString(m.State); st == "Disabled" || st == "Disabling" {
		logf("  warning: event source mapping %s is %s in AWS and stays so: its event sets no enabled state", format.ShortARN(arn), strings.ToUpper(st))
	}
}

func (d *Deployer) syncEventBridgeRule(ctx context.Context, logf LogFunc, ruleName, aliasArn, functionName, alias string, cfg eventBridgeEventConfig) error {
	patternJSON, err := json.Marshal(cfg.Pattern)
	if err != nil {
		return fmt.Errorf("marshaling event pattern: %w", err)
	}

	putRuleInput := &eventbridge.PutRuleInput{
		Name:         aws.String(ruleName),
		EventPattern: aws.String(string(patternJSON)),
	}

	if cfg.EventBus != "" {
		putRuleInput.EventBusName = aws.String(cfg.EventBus)
	}

	if err := d.setRuleState(ctx, logf, putRuleInput, cfg.EventBus, cfg.Enabled); err != nil {
		return err
	}

	ruleOutput, err := d.eventbridge.PutRule(ctx, putRuleInput)
	if err != nil {
		return fmt.Errorf("putting rule: %w", err)
	}

	if err := d.syncRuleTarget(ctx, ruleName, cfg.EventBus, functionName, alias, aliasArn, nil); err != nil {
		return err
	}

	return d.ensureLambdaPermission(ctx, functionName, alias, ruleName, aws.ToString(ruleOutput.RuleArn))
}

func (d *Deployer) syncScheduleRule(ctx context.Context, logf LogFunc, ruleName, aliasArn, functionName, alias string, cfg scheduleEventConfig) error {
	putRuleInput := &eventbridge.PutRuleInput{
		Name:               aws.String(ruleName),
		ScheduleExpression: aws.String(cfg.Rate),
	}

	if err := d.setRuleState(ctx, logf, putRuleInput, "", cfg.Enabled); err != nil {
		return err
	}

	ruleOutput, err := d.eventbridge.PutRule(ctx, putRuleInput)
	if err != nil {
		return fmt.Errorf("putting rule: %w", err)
	}

	var input *string

	if cfg.Input != nil {
		inputJSON, err := json.Marshal(cfg.Input)
		if err != nil {
			return fmt.Errorf("marshaling schedule input: %w", err)
		}

		input = aws.String(string(inputJSON))
	}

	if err := d.syncRuleTarget(ctx, ruleName, "", functionName, alias, aliasArn, input); err != nil {
		return err
	}

	return d.ensureLambdaPermission(ctx, functionName, alias, ruleName, aws.ToString(ruleOutput.RuleArn))
}

// syncRuleTarget makes the alias the only target of the rule that points at the
// function. A target that already points at function:alias keeps its id (a rule
// created by Serverless has its own); only when there is none is
// "<rule>-target" created. Other targets of the same function (a Serverless
// target on the unqualified function, a second alias target) are removed AFTER
// the alias target is in place, so the rule never has no target and never keeps
// two for the same function. Targets that point elsewhere are left alone.
func (d *Deployer) syncRuleTarget(ctx context.Context, ruleName, bus, functionName, alias, aliasArn string, input *string) error {
	var busName *string
	if bus != "" {
		busName = aws.String(bus)
	}

	var existing []eventrule.Target

	var token *string

	for {
		page, err := d.eventbridge.ListTargetsByRule(ctx, &eventbridge.ListTargetsByRuleInput{Rule: aws.String(ruleName), EventBusName: busName, NextToken: token})
		if err != nil {
			return fmt.Errorf("listing targets: %w", err)
		}

		for _, t := range page.Targets {
			existing = append(existing, eventrule.Target{ID: aws.ToString(t.Id), ARN: aws.ToString(t.Arn)})
		}

		if aws.ToString(page.NextToken) == "" {
			break
		}

		token = page.NextToken
	}

	keepID, remove := eventrule.PlanTargets(existing, ruleName, functionName, alias)

	out, err := d.eventbridge.PutTargets(ctx, &eventbridge.PutTargetsInput{
		Rule:         aws.String(ruleName),
		EventBusName: busName,
		Targets:      []ebtypes.Target{{Id: aws.String(keepID), Arn: aws.String(aliasArn), Input: input}},
	})
	if err != nil {
		return fmt.Errorf("putting targets: %w", err)
	}

	if out != nil && out.FailedEntryCount > 0 {
		return fmt.Errorf("putting targets: %d entries failed", out.FailedEntryCount)
	}

	if len(remove) == 0 {
		return nil
	}

	removed, err := d.eventbridge.RemoveTargets(ctx, &eventbridge.RemoveTargetsInput{Rule: aws.String(ruleName), EventBusName: busName, Ids: remove})
	if err != nil {
		return fmt.Errorf("removing duplicate targets: %w", err)
	}

	if removed != nil && removed.FailedEntryCount > 0 {
		return fmt.Errorf("removing duplicate targets: %d entries failed", removed.FailedEntryCount)
	}

	return nil
}

// ensureLambdaPermission lets the rule invoke function:alias. A statement that
// already allows exactly that (same principal, rule ARN and qualifier) is kept
// whatever its Sid is, so the permission Serverless created for an adopted rule
// is not duplicated.
func (d *Deployer) ensureLambdaPermission(ctx context.Context, functionName, alias, ruleName, ruleArn string) error {
	statementID := eventrule.StatementPrefix + ruleName

	statements, err := d.aliasPolicy(ctx, functionName, alias)
	if err != nil {
		return err
	}

	for _, stmt := range statements {
		if stmt.Sid == statementID || stmt.AllowsRule(functionName, alias, ruleArn) {
			return nil
		}
	}

	_, err = d.lambda.AddPermission(ctx, &lambda.AddPermissionInput{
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

func (d *Deployer) aliasPolicy(ctx context.Context, functionName, alias string) ([]eventrule.Statement, error) {
	out, err := d.lambda.GetPolicy(ctx, &lambda.GetPolicyInput{FunctionName: aws.String(functionName), Qualifier: aws.String(alias)})
	if err != nil {
		var notFound *types.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return nil, nil
		}

		return nil, fmt.Errorf("getting function policy: %w", err)
	}

	statements, err := eventrule.ParsePolicy(aws.ToString(out.Policy))
	if err != nil {
		return nil, fmt.Errorf("parsing function policy: %w", err)
	}

	return statements, nil
}

// removeStaleEventBridgeRules deletes the rules draft-deploy created for the
// function that the config no longer declares. A rule is only a candidate when
// the alias policy has the "eb-<rule>" statement draft-deploy adds AND its name is
// one draft-deploy builds ("<function>-eb-..." or "<function>-schedule-..."). A
// declared rule is never stale, whether its name is built or an explicit
// "ruleName". A rule that was adopted (a Serverless rule, an explicit ruleName) is
// never deleted by draft-deploy, even when the config stops declaring it.
func (d *Deployer) removeStaleEventBridgeRules(ctx context.Context, logf LogFunc, functionName, alias string, desiredRuleNames map[string]bool) error {
	statements, err := d.aliasPolicy(ctx, functionName, alias)
	if err != nil {
		return err
	}

	for _, stmt := range statements {
		if !strings.HasPrefix(stmt.Sid, eventrule.StatementPrefix) {
			continue
		}

		ruleName := strings.TrimPrefix(stmt.Sid, eventrule.StatementPrefix)
		if desiredRuleNames[ruleName] {
			continue
		}

		if !eventrule.BuiltByDeploy(functionName, ruleName) {
			logf("  Keeping rule %s: it was not created by draft-deploy", ruleName)

			continue
		}

		sourceArn := stmt.SourceARN()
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
