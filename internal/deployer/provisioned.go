package deployer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

const (
	provisionedReadyTimeout  = 15 * time.Minute
	provisionedPollInterval  = 5 * time.Second
	provisionedPutMaxAttempt = 3
)

type provisionedConcurrencyClient interface {
	GetAlias(context.Context, *lambda.GetAliasInput, ...func(*lambda.Options)) (*lambda.GetAliasOutput, error)
	GetProvisionedConcurrencyConfig(context.Context, *lambda.GetProvisionedConcurrencyConfigInput, ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error)
	PutProvisionedConcurrencyConfig(context.Context, *lambda.PutProvisionedConcurrencyConfigInput, ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error)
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

// applyProvisionedConcurrency runs after the alias points at green. Lambda
// moves an alias's existing provisioned concurrency to the new version on its
// own, and rejects configuration changes while that move is in progress, so
// the config is only written when the desired value differs from current.
func applyProvisionedConcurrency(ctx context.Context, client provisionedConcurrencyClient, logf LogFunc, functionName, alias string, current provisionedConcurrency, desired int, sleep func(context.Context) error) error {
	if current.Exists {
		if err := waitProvisionedConcurrencyReady(ctx, client, functionName, alias, sleep); err != nil {
			return err
		}
		if current.Requested == desired {
			logf("Provisioned concurrency unchanged (%d); ready on the new version", desired)
			return nil
		}
	}

	logf("Setting provisioned concurrency to %d", desired)
	for attempt := 1; ; attempt++ {
		_, err := client.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{
			FunctionName:                    aws.String(functionName),
			Qualifier:                       aws.String(alias),
			ProvisionedConcurrentExecutions: aws.Int32(int32(desired)),
		})
		if err == nil {
			break
		}
		if !isWeightedAliasConflict(err) || attempt == provisionedPutMaxAttempt {
			return fmt.Errorf("setting provisioned concurrency: %w", err)
		}
		// The alias move started after the previous wait observed it ready.
		if err := waitProvisionedConcurrencyReady(ctx, client, functionName, alias, sleep); err != nil {
			return err
		}
	}
	return waitProvisionedConcurrencyReady(ctx, client, functionName, alias, sleep)
}

// waitProvisionedConcurrencyReady waits until the alias routes to a single
// version and its provisioned concurrency is READY.
func waitProvisionedConcurrencyReady(ctx context.Context, client provisionedConcurrencyClient, functionName, alias string, sleep func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, provisionedReadyTimeout)
	defer cancel()
	for {
		ready, err := provisionedConcurrencyReady(ctx, client, functionName, alias)
		if err != nil || ready {
			return err
		}
		if err := sleep(ctx); err != nil {
			return fmt.Errorf("waiting for provisioned concurrency on %s:%s: %w", functionName, alias, err)
		}
	}
}

func provisionedConcurrencyReady(ctx context.Context, client provisionedConcurrencyClient, functionName, alias string) (bool, error) {
	aliasOut, err := client.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(functionName), Name: aws.String(alias)})
	if err != nil {
		return false, fmt.Errorf("reading alias %s: %w", alias, err)
	}
	if aliasOut.RoutingConfig != nil && len(aliasOut.RoutingConfig.AdditionalVersionWeights) > 0 {
		return false, nil
	}

	out, err := client.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(functionName),
		Qualifier:    aws.String(alias),
	})
	if err != nil {
		return false, fmt.Errorf("reading provisioned concurrency: %w", err)
	}
	switch out.Status {
	case types.ProvisionedConcurrencyStatusEnumReady:
		return true, nil
	case types.ProvisionedConcurrencyStatusEnumFailed:
		return false, fmt.Errorf("provisioned concurrency failed on %s:%s: %s", functionName, alias, aws.ToString(out.StatusReason))
	default:
		return false, nil
	}
}

func isWeightedAliasConflict(err error) bool {
	var invalid *types.InvalidParameterValueException
	return errors.As(err, &invalid) && strings.Contains(invalid.ErrorMessage(), "Alias with weights")
}

func provisionedPollSleep(ctx context.Context) error {
	timer := time.NewTimer(provisionedPollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
