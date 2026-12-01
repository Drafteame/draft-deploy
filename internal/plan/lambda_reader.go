package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
)

// LambdaAPI is the Lambda read surface of the plan (the limited client of lambdaclient satisfies it).
type LambdaAPI interface {
	GetFunction(ctx context.Context, in *lambda.GetFunctionInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error)
	GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error)
	GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error)
	GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error)
	ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, opts ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error)
	GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, opts ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error)
}

type LambdaReader struct {
	Client      LambdaAPI
	EventBridge *eventbridge.Client
}

// ReadLambda performs only Lambda read operations. The unqualified function
// response is retained as Latest while the alias-qualified response is used as
// the live configuration for comparison.
func (r LambdaReader) ReadLambda(ctx context.Context, name, alias string) (LambdaState, error) {
	latest, err := r.Client.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: awssdk.String(name)})
	if err != nil {
		var missing *types.ResourceNotFoundException
		if errors.As(err, &missing) {
			return LambdaState{}, nil
		}
		return LambdaState{}, fmt.Errorf("getting function %s: %w", name, err)
	}
	if latest.Configuration == nil {
		return LambdaState{}, fmt.Errorf("function %s returned no configuration", name)
	}

	state := LambdaState{Exists: true, Alias: alias, Latest: functionVersion(latest.Configuration)}
	if latest.TagsError != nil {
		return LambdaState{}, fmt.Errorf("reading tags for %s: %s", name, awssdk.ToString(latest.TagsError.Message))
	}
	state.Tags = latest.Tags
	state.Reserved = intPointer(concurrencyValue(latest.Concurrency))

	if alias == "" {
		return state, nil
	}
	live, err := r.Client.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: awssdk.String(name), Qualifier: awssdk.String(alias)})
	if err != nil {
		return LambdaState{}, fmt.Errorf("getting alias %s for function %s: %w", alias, name, err)
	}
	if live.Configuration == nil {
		return LambdaState{}, fmt.Errorf("alias %s for function %s returned no configuration", alias, name)
	}
	state.Live = functionVersion(live.Configuration)
	copyVersion(&state, state.Live)
	if aliasOutput, aliasErr := r.Client.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: awssdk.String(name), Name: awssdk.String(alias)}); aliasErr != nil {
		return LambdaState{}, fmt.Errorf("getting alias %s for function %s: %w", alias, name, aliasErr)
	} else {
		state.LiveVersion = awssdk.ToString(aliasOutput.FunctionVersion)
		state.SplitAlias = aliasOutput.RoutingConfig != nil && len(aliasOutput.RoutingConfig.AdditionalVersionWeights) > 0
	}
	if provisioned, provisionedErr := r.Client.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: awssdk.String(name), Qualifier: awssdk.String(alias)}); provisionedErr == nil {
		state.Provisioned = intPointer(provisioned.RequestedProvisionedConcurrentExecutions)
	} else {
		var missing *types.ResourceNotFoundException
		var noConfig *types.ProvisionedConcurrencyConfigNotFoundException
		if !errors.As(provisionedErr, &missing) && !errors.As(provisionedErr, &noConfig) {
			return LambdaState{}, fmt.Errorf("getting provisioned concurrency for %s:%s: %w", name, alias, provisionedErr)
		}
	}
	if invoke, invokeErr := r.Client.GetFunctionEventInvokeConfig(ctx, &lambda.GetFunctionEventInvokeConfigInput{FunctionName: awssdk.String(name), Qualifier: awssdk.String(alias)}); invokeErr == nil {
		state.Destinations = &config.Destinations{}
		if invoke.DestinationConfig != nil {
			if invoke.DestinationConfig.OnFailure != nil {
				state.Destinations.OnFailure = awssdk.ToString(invoke.DestinationConfig.OnFailure.Destination)
			}
			if invoke.DestinationConfig.OnSuccess != nil {
				state.Destinations.OnSuccess = awssdk.ToString(invoke.DestinationConfig.OnSuccess.Destination)
			}
		}
	} else {
		var missing *types.ResourceNotFoundException
		if !errors.As(invokeErr, &missing) {
			return LambdaState{}, fmt.Errorf("getting async destinations for %s:%s: %w", name, alias, invokeErr)
		}
	}
	return state, nil
}

func (r LambdaReader) ReadEventMappings(ctx context.Context, name, alias string) ([]EventMapping, error) {
	qualified := name
	if alias != "" {
		qualified += ":" + alias
	}
	var result []EventMapping
	var marker *string
	for {
		out, err := r.Client.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{FunctionName: awssdk.String(qualified), Marker: marker})
		if err != nil {
			return nil, fmt.Errorf("listing event source mappings for %s: %w", qualified, err)
		}
		for _, mapping := range out.EventSourceMappings {
			item := EventMapping{SourceARN: awssdk.ToString(mapping.EventSourceArn), BatchSize: intValue(mapping.BatchSize), BatchWindow: intValue(mapping.MaximumBatchingWindowInSeconds)}
			for _, responseType := range mapping.FunctionResponseTypes {
				item.ResponseTypes = append(item.ResponseTypes, string(responseType))
			}
			if mapping.ScalingConfig != nil {
				item.MaximumConcurrency = intPointer(mapping.ScalingConfig.MaximumConcurrency)
			}
			result = append(result, item)
		}
		if awssdk.ToString(out.NextMarker) == "" {
			return result, nil
		}
		marker = out.NextMarker
	}
}

func (r LambdaReader) ReadAliasPolicy(ctx context.Context, name, alias string) ([]byte, error) {
	out, err := r.Client.GetPolicy(ctx, &lambda.GetPolicyInput{FunctionName: awssdk.String(name), Qualifier: awssdk.String(alias)})
	if err != nil {
		var missing *types.ResourceNotFoundException
		if errors.As(err, &missing) {
			return []byte(`{"Statement":[]}`), nil
		}
		return nil, fmt.Errorf("getting policy for %s:%s: %w", name, alias, err)
	}
	return []byte(awssdk.ToString(out.Policy)), nil
}

func (r LambdaReader) ReadEventRules(ctx context.Context, function config.ResolvedFunction) ([]ObservedEventRule, error) {
	if r.EventBridge == nil {
		return nil, fmt.Errorf("EventBridge reader is not configured")
	}
	namePrefix := function.AWSName + "-"
	buses := map[string]bool{"": true}
	for _, rule := range DesiredEventRules(function) {
		buses[rule.EventBus] = true
	}
	var result []ObservedEventRule
	for bus := range buses {
		var token *string
		for {
			out, err := r.EventBridge.ListRules(ctx, &eventbridge.ListRulesInput{NamePrefix: awssdk.String(namePrefix), EventBusName: optionalEventBus(bus), NextToken: token})
			if err != nil {
				return nil, fmt.Errorf("listing EventBridge rules on bus %q: %w", bus, err)
			}
			for _, rule := range out.Rules {
				name := awssdk.ToString(rule.Name)
				targets, targetErr := r.EventBridge.ListTargetsByRule(ctx, &eventbridge.ListTargetsByRuleInput{Rule: awssdk.String(name), EventBusName: optionalEventBus(bus)})
				if targetErr != nil {
					return nil, fmt.Errorf("listing targets for rule %s: %w", name, targetErr)
				}
				for _, target := range targets.Targets {
					if sameTarget(awssdk.ToString(target.Arn), functionAliasARN(function)) {
						result = append(result, ObservedEventRule{Name: name, EventBus: awssdk.ToString(rule.EventBusName), Pattern: parseJSON(rule.EventPattern), Schedule: awssdk.ToString(rule.ScheduleExpression), Input: parseJSON(target.Input), TargetARN: awssdk.ToString(target.Arn)})
						break
					}
				}
			}
			if awssdk.ToString(out.NextToken) == "" {
				break
			}
			token = out.NextToken
		}
	}
	return result, nil
}

func optionalEventBus(bus string) *string {
	if bus == "" {
		return nil
	}
	return awssdk.String(bus)
}
func parseJSON(value *string) any {
	if value == nil {
		return nil
	}
	var result any
	if json.Unmarshal([]byte(*value), &result) != nil {
		return *value
	}
	return result
}

func functionVersion(c *types.FunctionConfiguration) *LambdaVersionState {
	v := &LambdaVersionState{Runtime: string(c.Runtime), MemorySize: intValue(c.MemorySize), Timeout: intValue(c.Timeout), Role: awssdk.ToString(c.Role), Environment: map[string]string{}, VPC: &config.VPCConfig{}}
	if c.Environment != nil {
		v.Environment = c.Environment.Variables
	}
	for _, layer := range c.Layers {
		v.Layers = append(v.Layers, awssdk.ToString(layer.Arn))
	}
	if c.VpcConfig != nil {
		v.VPC.SecurityGroupIDs = c.VpcConfig.SecurityGroupIds
		v.VPC.SubnetIDs = c.VpcConfig.SubnetIds
	}
	if len(v.VPC.SecurityGroupIDs) == 0 && len(v.VPC.SubnetIDs) == 0 {
		v.VPC = nil
	}
	if len(c.Architectures) > 0 {
		v.Architecture = string(c.Architectures[0])
	}
	return v
}

func copyVersion(state *LambdaState, v *LambdaVersionState) {
	state.Runtime, state.MemorySize, state.Timeout, state.Role, state.Architecture = v.Runtime, v.MemorySize, v.Timeout, v.Role, v.Architecture
	state.Environment, state.Layers, state.VPC = v.Environment, v.Layers, v.VPC
}

func intValue(v *int32) int {
	if v == nil {
		return 0
	}
	return int(*v)
}
func intPointer(v *int32) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

type LambdaVersionState struct {
	Runtime, Architecture, Role string
	MemorySize, Timeout         int
	Environment                 map[string]string
	Layers                      []string
	VPC                         *config.VPCConfig
}

func concurrencyValue(v *types.Concurrency) *int32 {
	if v == nil {
		return nil
	}
	return v.ReservedConcurrentExecutions
}
