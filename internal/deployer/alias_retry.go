package deployer

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
)

const aliasUpdateMaxAttempts = 3

type aliasTrafficClient interface {
	GetAlias(context.Context, *lambda.GetAliasInput, ...func(*lambda.Options)) (*lambda.GetAliasOutput, error)
	UpdateAlias(context.Context, *lambda.UpdateAliasInput, ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error)
}

func updateAliasWithRetry(ctx context.Context, client aliasTrafficClient, input *lambda.UpdateAliasInput, green, blue string, greenPercent int, sleep func(context.Context, int) error) (aliasState, error) {
	for attempt := 0; attempt < aliasUpdateMaxAttempts; attempt++ {
		out, err := client.UpdateAlias(ctx, input)
		if err == nil {
			return aliasStateFromUpdate(out, green, greenPercent, blue), nil
		}
		if !isLambdaThrottle(err) {
			return aliasState{}, err
		}

		observed, readErr := client.GetAlias(ctx, &lambda.GetAliasInput{
			FunctionName: input.FunctionName,
			Name:         input.Name,
		})
		if readErr == nil && aliasOutputMatches(observed, green, blue, greenPercent) {
			return aliasStateFromOutput(observed), nil
		}
		if readErr != nil && !isLambdaThrottle(readErr) {
			return aliasState{}, fmt.Errorf("checking alias after throttling: %w", readErr)
		}
		if readErr == nil && input.RevisionId != nil && aws.ToString(observed.RevisionId) != aws.ToString(input.RevisionId) {
			return aliasState{}, errors.New("alias changed while recovering from throttling")
		}
		if attempt+1 < aliasUpdateMaxAttempts {
			if err := sleep(ctx, attempt); err != nil {
				return aliasState{}, err
			}
		}
	}
	return aliasState{}, fmt.Errorf("updating alias after %d attempts: throttling", aliasUpdateMaxAttempts)
}

func aliasOutputMatches(out *lambda.GetAliasOutput, green, blue string, greenPercent int) bool {
	if out == nil || aws.ToString(out.FunctionVersion) != green {
		return false
	}
	if greenPercent == 100 {
		return out.RoutingConfig == nil || len(out.RoutingConfig.AdditionalVersionWeights) == 0
	}
	if out.RoutingConfig == nil || len(out.RoutingConfig.AdditionalVersionWeights) != 1 {
		return false
	}
	return out.RoutingConfig.AdditionalVersionWeights[blue] == float64(100-greenPercent)/100
}

func aliasStateFromOutput(out *lambda.GetAliasOutput) aliasState {
	weights := map[string]float64{}
	if out.RoutingConfig != nil {
		for version, weight := range out.RoutingConfig.AdditionalVersionWeights {
			weights[version] = weight
		}
	}
	return aliasState{ARN: aws.ToString(out.AliasArn), Version: aws.ToString(out.FunctionVersion), Revision: aws.ToString(out.RevisionId), Weights: weights}
}

func aliasStateFromUpdate(out *lambda.UpdateAliasOutput, green string, greenPercent int, blue string) aliasState {
	weights := map[string]float64{}
	if greenPercent < 100 {
		weights[blue] = float64(100-greenPercent) / 100
	}
	return aliasState{ARN: aws.ToString(out.AliasArn), Version: green, Revision: aws.ToString(out.RevisionId), Weights: weights}
}

func aliasRetrySleep(ctx context.Context, attempt int) error {
	return sleepWithBackoff(ctx, attempt)
}

var _ aliasTrafficClient = (*lambda.Client)(nil)
