package deployer

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

type provisionedConcurrencyClient interface {
	GetAlias(context.Context, *lambda.GetAliasInput, ...func(*lambda.Options)) (*lambda.GetAliasOutput, error)
	GetProvisionedConcurrencyConfig(context.Context, *lambda.GetProvisionedConcurrencyConfigInput, ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error)
	DeleteProvisionedConcurrencyConfig(context.Context, *lambda.DeleteProvisionedConcurrencyConfigInput, ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error)
}

var _ provisionedConcurrencyClient = (*lambda.Client)(nil)

// provisionedConcurrency is the provisioned concurrency requested on an alias.
type provisionedConcurrency struct {
	Requested int
	Exists    bool
}

// prepareAliasResources runs before any alias-scoped change on an existing
// function. A missing alias is reported and left for the rollout to create;
// otherwise stale provisioned concurrency is removed when none is desired.
func prepareAliasResources(ctx context.Context, client provisionedConcurrencyClient, logf LogFunc, functionName, alias string, desired *int) error {
	_, err := client.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(functionName), Name: aws.String(alias)})
	if err != nil {
		var notFound *types.ResourceNotFoundException
		if !errors.As(err, &notFound) {
			return fmt.Errorf("reading alias %s: %w", alias, err)
		}
		logf("WARNING: alias %s is missing on existing function %s; it will be created", alias, functionName)
		return nil
	}

	if desired != nil {
		logf("Provisioned concurrency configured; rollout will use a direct flip")
		return nil
	}

	current, err := readProvisionedConcurrency(ctx, client, functionName, alias)
	if err != nil {
		return err
	}
	if !current.Exists {
		return nil
	}
	logf("Removing provisioned concurrency %d from alias %s", current.Requested, alias)
	_, err = client.DeleteProvisionedConcurrencyConfig(ctx, &lambda.DeleteProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(functionName),
		Qualifier:    aws.String(alias),
	})
	var notFound *types.ProvisionedConcurrencyConfigNotFoundException
	if err != nil && !errors.As(err, &notFound) {
		return fmt.Errorf("deleting provisioned concurrency: %w", err)
	}
	return nil
}

func readProvisionedConcurrency(ctx context.Context, client provisionedConcurrencyClient, functionName, alias string) (provisionedConcurrency, error) {
	out, err := client.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(functionName),
		Qualifier:    aws.String(alias),
	})
	if err != nil {
		var notFound *types.ProvisionedConcurrencyConfigNotFoundException
		if errors.As(err, &notFound) {
			return provisionedConcurrency{}, nil
		}
		return provisionedConcurrency{}, fmt.Errorf("reading provisioned concurrency: %w", err)
	}
	return provisionedConcurrency{Requested: int(aws.ToInt32(out.RequestedProvisionedConcurrentExecutions)), Exists: true}, nil
}
