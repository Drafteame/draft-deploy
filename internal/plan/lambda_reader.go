package plan

import (
	"context"
	"errors"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type LambdaReader struct{ Client *lambda.Client }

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
		if !errors.As(provisionedErr, &missing) {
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
	state.Runtime, state.MemorySize, state.Timeout, state.Role = v.Runtime, v.MemorySize, v.Timeout, v.Role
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
