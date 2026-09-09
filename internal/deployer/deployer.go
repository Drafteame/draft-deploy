package deployer

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/pkg/format"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

// LogFunc logs a formatted message, typically with a function-specific prefix.
type LogFunc func(format string, args ...any)

type DeployParams struct {
	FunctionName           string
	Stage                  string
	ZipFile                []byte
	Alias                  string
	Timeout                int
	MemorySize             int
	Role                   string
	Runtime                string
	Architecture           string
	Environment            map[string]string
	Layers                 []string
	VPC                    *config.VPCConfig
	Concurrency            *int
	ProvisionedConcurrency *int
	Events                 []map[string]any
	Destinations           *config.Destinations
	Tags                   map[string]string
	KeepVersions           int
	Logf                   LogFunc
	HealthPayload          []byte
	HealthEnabled          bool
	HealthResponseRequired bool
	ForceResolveTo         string
	RolloutStrategy        RolloutStrategy
	RolloutPolicy          *RolloutConfig
	Source                 config.DeploySource
}

type DeployResult struct {
	Version        string
	BlueVersion    string
	Strategy       string
	RollbackReason string
	Created        bool
	PrunedCount    int
}

type Deployer struct {
	lambda      *lambda.Client
	eventbridge *eventbridge.Client
	cloudwatch  *cloudwatch.Client
}

// New builds a Deployer on top of an already-loaded AWS config.
func New(cfg aws.Config) *Deployer {
	return &Deployer{
		lambda:      lambda.NewFromConfig(cfg),
		eventbridge: eventbridge.NewFromConfig(cfg),
		cloudwatch:  cloudwatch.NewFromConfig(cfg),
	}
}

func GoArch(architecture string) string {
	if architecture == "x86_64" {
		return "amd64"
	}

	return "arm64"
}

func (d *Deployer) Deploy(ctx context.Context, params DeployParams) (*DeployResult, error) {
	logf := params.Logf

	functionArn, created, err := d.ensureFunction(ctx, params)
	if err != nil {
		return nil, err
	}

	if params.Concurrency != nil {
		logf("Setting reserved concurrency to %d", *params.Concurrency)

		if err := d.putReservedConcurrency(ctx, params.FunctionName, *params.Concurrency); err != nil {
			return nil, fmt.Errorf("setting reserved concurrency: %w", err)
		}
	} else if !created {
		if err := d.deleteReservedConcurrency(ctx, params.FunctionName); err != nil {
			return nil, fmt.Errorf("removing reserved concurrency: %w", err)
		}
	}

	if !created {
		if params.ProvisionedConcurrency == nil {
			if err := d.deleteProvisionedConcurrency(ctx, params.FunctionName, params.Alias); err != nil {
				return nil, fmt.Errorf("removing provisioned concurrency: %w", err)
			}
		} else {
			logf("Provisioned concurrency configured; rollout will use a direct flip")
		}
	}
	if params.ForceResolveTo != "" {
		if err := d.forceResolveAlias(ctx, params.FunctionName, params.Alias, params.ForceResolveTo); err != nil {
			return nil, fmt.Errorf("resolving split alias: %w", err)
		}
	}
	policy := DefaultRolloutConfig()
	if params.RolloutPolicy != nil {
		policy = *params.RolloutPolicy
	}
	result, err := d.deployBlueGreen(ctx, params, created, functionArn, policy)
	if err != nil {
		return result, err
	}

	if params.KeepVersions > 0 {
		pruned, err := d.pruneVersions(ctx, logf, params.FunctionName, params.KeepVersions)
		if err != nil {
			log.Warnf("%s: version pruning failed: %v", params.FunctionName, err)
		} else {
			result.PrunedCount = pruned
		}
	}

	return result, nil
}

func (d *Deployer) ensureFunction(ctx context.Context, params DeployParams) (functionArn string, created bool, err error) {
	output, getErr := d.lambda.GetFunction(ctx, &lambda.GetFunctionInput{
		FunctionName: aws.String(params.FunctionName),
	})

	if getErr != nil {
		var notFound *types.ResourceNotFoundException
		if !errors.As(getErr, &notFound) {
			return "", false, fmt.Errorf("checking function: %w", getErr)
		}

		arn, err := d.createFunction(ctx, params)
		return arn, true, err
	}

	arn, err := d.updateFunction(ctx, params, aws.ToString(output.Configuration.FunctionArn))
	return arn, false, err
}

func (d *Deployer) createFunction(ctx context.Context, params DeployParams) (string, error) {
	logf := params.Logf
	logf("Creating function...")

	arch := archFromString(params.Architecture)

	input := &lambda.CreateFunctionInput{
		FunctionName:  aws.String(params.FunctionName),
		Runtime:       types.Runtime(params.Runtime),
		Handler:       aws.String("bootstrap"),
		Role:          aws.String(params.Role),
		Code:          &types.FunctionCode{ZipFile: params.ZipFile},
		Timeout:       aws.Int32(int32(params.Timeout)),
		MemorySize:    aws.Int32(int32(params.MemorySize)),
		Architectures: []types.Architecture{arch},
		PackageType:   types.PackageTypeZip,
	}

	if len(params.Environment) > 0 {
		input.Environment = &types.Environment{Variables: params.Environment}
	}

	if params.VPC != nil {
		input.VpcConfig = &types.VpcConfig{
			SecurityGroupIds: params.VPC.SecurityGroupIDs,
			SubnetIds:        params.VPC.SubnetIDs,
		}
	}

	if len(params.Layers) > 0 {
		input.Layers = params.Layers
	}

	if len(params.Tags) > 0 {
		input.Tags = params.Tags
	}

	output, err := d.lambda.CreateFunction(ctx, input)
	if err != nil {
		return "", fmt.Errorf("creating function: %w", err)
	}

	logf("Waiting for function to become active...")

	if err := d.waitForActive(ctx, params.FunctionName); err != nil {
		return "", fmt.Errorf("waiting for function to become active: %w", err)
	}

	return aws.ToString(output.FunctionArn), nil
}

func (d *Deployer) updateFunction(ctx context.Context, params DeployParams, functionArn string) (string, error) {
	logf := params.Logf
	arch := archFromString(params.Architecture)

	logf("Updating code...")

	if err := d.updateCode(ctx, params.FunctionName, params.ZipFile, arch); err != nil {
		return "", fmt.Errorf("updating code: %w", err)
	}

	if err := d.waitForReady(ctx, params.FunctionName); err != nil {
		return "", fmt.Errorf("waiting after code update: %w", err)
	}

	logf("Updating configuration...")

	if err := d.updateConfiguration(ctx, params); err != nil {
		return "", fmt.Errorf("updating configuration: %w", err)
	}

	if err := d.waitForReady(ctx, params.FunctionName); err != nil {
		return "", fmt.Errorf("waiting after config update: %w", err)
	}

	if err := d.syncTags(ctx, functionArn, params.Tags); err != nil {
		return "", fmt.Errorf("syncing tags: %w", err)
	}

	return functionArn, nil
}

func archFromString(s string) types.Architecture {
	if s == "x86_64" {
		return types.ArchitectureX8664
	}

	return types.ArchitectureArm64
}

func (d *Deployer) updateCode(ctx context.Context, functionName string, zipFile []byte, arch types.Architecture) error {
	_, err := d.lambda.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{
		FunctionName:  aws.String(functionName),
		ZipFile:       zipFile,
		Architectures: []types.Architecture{arch},
		Publish:       false,
	})

	return err
}

func (d *Deployer) updateConfiguration(ctx context.Context, params DeployParams) error {
	input := &lambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(params.FunctionName),
	}

	if params.Timeout > 0 {
		input.Timeout = aws.Int32(int32(params.Timeout))
	}

	if params.MemorySize > 0 {
		input.MemorySize = aws.Int32(int32(params.MemorySize))
	}

	if params.Role != "" {
		input.Role = aws.String(params.Role)
	}

	if len(params.Environment) > 0 {
		input.Environment = &types.Environment{Variables: params.Environment}
	}

	if params.VPC != nil {
		input.VpcConfig = &types.VpcConfig{
			SecurityGroupIds: params.VPC.SecurityGroupIDs,
			SubnetIds:        params.VPC.SubnetIDs,
		}
	}

	if len(params.Layers) > 0 {
		input.Layers = params.Layers
	}

	_, err := d.lambda.UpdateFunctionConfiguration(ctx, input)

	return err
}

func (d *Deployer) putReservedConcurrency(ctx context.Context, functionName string, value int) error {
	_, err := d.lambda.PutFunctionConcurrency(ctx, &lambda.PutFunctionConcurrencyInput{
		FunctionName:                 aws.String(functionName),
		ReservedConcurrentExecutions: aws.Int32(int32(value)),
	})

	return err
}

func (d *Deployer) syncTags(ctx context.Context, functionArn string, desired map[string]string) error {
	current, err := d.lambda.ListTags(ctx, &lambda.ListTagsInput{
		Resource: aws.String(functionArn),
	})
	if err != nil {
		return fmt.Errorf("listing tags: %w", err)
	}

	var toSet map[string]string
	for k, v := range desired {
		if current.Tags[k] != v {
			if toSet == nil {
				toSet = make(map[string]string)
			}
			toSet[k] = v
		}
	}

	var toRemove []string
	for k := range current.Tags {
		// AWS adds reserved tags (for example aws:cloudformation:*). They
		// cannot be removed by callers and are outside this controller's
		// declared state.
		if !strings.HasPrefix(k, "aws:") {
			if _, ok := desired[k]; !ok {
				toRemove = append(toRemove, k)
			}
		}
	}

	if len(toSet) > 0 {
		if _, err := d.lambda.TagResource(ctx, &lambda.TagResourceInput{
			Resource: aws.String(functionArn),
			Tags:     toSet,
		}); err != nil {
			return fmt.Errorf("setting tags: %w", err)
		}
	}

	if len(toRemove) > 0 {
		if _, err := d.lambda.UntagResource(ctx, &lambda.UntagResourceInput{
			Resource: aws.String(functionArn),
			TagKeys:  toRemove,
		}); err != nil {
			return fmt.Errorf("removing tags: %w", err)
		}
	}

	return nil
}

func (d *Deployer) syncDestinations(ctx context.Context, logf LogFunc, functionName, alias string, dest *config.Destinations) error {
	input := &lambda.PutFunctionEventInvokeConfigInput{
		FunctionName:      aws.String(functionName + ":" + alias),
		DestinationConfig: &types.DestinationConfig{},
	}

	if dest.OnFailure != "" {
		logf("Setting destination onFailure → %s", format.ShortARN(dest.OnFailure))
		input.DestinationConfig.OnFailure = &types.OnFailure{
			Destination: aws.String(dest.OnFailure),
		}
	}

	if dest.OnSuccess != "" {
		logf("Setting destination onSuccess → %s", format.ShortARN(dest.OnSuccess))
		input.DestinationConfig.OnSuccess = &types.OnSuccess{
			Destination: aws.String(dest.OnSuccess),
		}
	}

	_, err := d.lambda.PutFunctionEventInvokeConfig(ctx, input)
	return err
}

func (d *Deployer) deleteReservedConcurrency(ctx context.Context, functionName string) error {
	_, err := d.lambda.DeleteFunctionConcurrency(ctx, &lambda.DeleteFunctionConcurrencyInput{
		FunctionName: aws.String(functionName),
	})

	return err
}

func (d *Deployer) putProvisionedConcurrency(ctx context.Context, functionName, alias string, value int) error {
	_, err := d.lambda.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{
		FunctionName:                    aws.String(functionName),
		Qualifier:                       aws.String(alias),
		ProvisionedConcurrentExecutions: aws.Int32(int32(value)),
	})

	return err
}

func (d *Deployer) deleteProvisionedConcurrency(ctx context.Context, functionName, alias string) error {
	_, err := d.lambda.DeleteProvisionedConcurrencyConfig(ctx, &lambda.DeleteProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(functionName),
		Qualifier:    aws.String(alias),
	})

	if err != nil {
		var notFound *types.ProvisionedConcurrencyConfigNotFoundException
		if errors.As(err, &notFound) {
			return nil
		}

		return fmt.Errorf("deleting provisioned concurrency: %w", err)
	}

	return nil
}

func (d *Deployer) pruneVersions(ctx context.Context, logf LogFunc, functionName string, keep int) (int, error) {
	aliasedVersions, err := d.listAliasedVersions(ctx, functionName)
	if err != nil {
		return 0, fmt.Errorf("listing aliases: %w", err)
	}

	var allVersions []int
	var nextMarker *string

	for {
		output, err := d.lambda.ListVersionsByFunction(ctx, &lambda.ListVersionsByFunctionInput{
			FunctionName: aws.String(functionName),
			Marker:       nextMarker,
		})
		if err != nil {
			return 0, fmt.Errorf("listing versions: %w", err)
		}

		for _, v := range output.Versions {
			ver := aws.ToString(v.Version)
			if ver == "$LATEST" {
				continue
			}

			n, err := strconv.Atoi(ver)
			if err != nil {
				continue
			}

			allVersions = append(allVersions, n)
		}

		if output.NextMarker == nil {
			break
		}

		nextMarker = output.NextMarker
	}

	if len(allVersions) <= keep {
		return 0, nil
	}

	sort.Sort(sort.Reverse(sort.IntSlice(allVersions)))

	toPrune := allVersions[keep:]
	pruned := 0

	for _, v := range toPrune {
		ver := strconv.Itoa(v)

		if aliasedVersions[ver] {
			continue
		}

		_, err := d.lambda.DeleteFunction(ctx, &lambda.DeleteFunctionInput{
			FunctionName: aws.String(functionName),
			Qualifier:    aws.String(ver),
		})
		if err != nil {
			var notFound *types.ResourceNotFoundException
			if errors.As(err, &notFound) {
				continue
			}

			return pruned, fmt.Errorf("deleting version %s: %w", ver, err)
		}

		pruned++
	}

	if pruned > 0 {
		logf("Pruned %d old version(s) (keeping %d)", pruned, keep)
	}

	return pruned, nil
}

func (d *Deployer) listAliasedVersions(ctx context.Context, functionName string) (map[string]bool, error) {
	versions := make(map[string]bool)
	var nextMarker *string

	for {
		output, err := d.lambda.ListAliases(ctx, &lambda.ListAliasesInput{
			FunctionName: aws.String(functionName),
			Marker:       nextMarker,
		})
		if err != nil {
			return nil, err
		}

		for _, alias := range output.Aliases {
			versions[aws.ToString(alias.FunctionVersion)] = true

			if alias.RoutingConfig != nil {
				for ver := range alias.RoutingConfig.AdditionalVersionWeights {
					versions[ver] = true
				}
			}
		}

		if output.NextMarker == nil {
			break
		}

		nextMarker = output.NextMarker
	}

	return versions, nil
}

func (d *Deployer) waitForActive(ctx context.Context, functionName string) error {
	for attempt := 0; ; attempt++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		output, err := d.lambda.GetFunction(ctx, &lambda.GetFunctionInput{
			FunctionName: aws.String(functionName),
		})
		if err != nil {
			if isLambdaThrottle(err) {
				if err := sleepWithBackoff(ctx, attempt); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("getting function status: %w", err)
		}

		switch output.Configuration.State {
		case types.StateActive:
			return nil
		case types.StateFailed:
			reason := aws.ToString(output.Configuration.StateReason)
			return fmt.Errorf("function activation failed: %s", reason)
		case types.StatePending:
			if err := sleepWithBackoff(ctx, attempt); err != nil {
				return err
			}
		default:
			if err := sleepWithBackoff(ctx, attempt); err != nil {
				return err
			}
		}
	}
}

func (d *Deployer) waitForReady(ctx context.Context, functionName string) error {
	for attempt := 0; ; attempt++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		output, err := d.lambda.GetFunction(ctx, &lambda.GetFunctionInput{
			FunctionName: aws.String(functionName),
		})
		if err != nil {
			if isLambdaThrottle(err) {
				if err := sleepWithBackoff(ctx, attempt); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("getting function status: %w", err)
		}

		switch output.Configuration.LastUpdateStatus {
		case types.LastUpdateStatusSuccessful:
			return nil
		case types.LastUpdateStatusFailed:
			reason := aws.ToString(output.Configuration.LastUpdateStatusReason)
			return fmt.Errorf("function update failed: %s", reason)
		case types.LastUpdateStatusInProgress:
			if err := sleepWithBackoff(ctx, attempt); err != nil {
				return err
			}
		default:
			if err := sleepWithBackoff(ctx, attempt); err != nil {
				return err
			}
		}
	}
}

func isLambdaThrottle(err error) bool {
	var throttle *types.TooManyRequestsException
	return errors.As(err, &throttle)
}

func sleepWithBackoff(ctx context.Context, attempt int) error {
	delay := time.Second
	for i := 0; i < attempt && delay < 5*time.Second; i++ {
		delay *= 2
	}
	if delay > 5*time.Second {
		delay = 5 * time.Second
	}
	// Jitter prevents deploy matrices from retrying in lockstep. Keep a one
	// second floor so a throttle never turns into an immediate retry.
	delay = max(time.Second, time.Duration(rand.Int63n(int64(delay)+1)))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (d *Deployer) publishVersion(ctx context.Context, functionName string) (string, error) {
	output, err := d.lambda.PublishVersion(ctx, &lambda.PublishVersionInput{
		FunctionName: aws.String(functionName),
	})
	if err != nil {
		return "", err
	}

	return aws.ToString(output.Version), nil
}

func (d *Deployer) ensureAlias(ctx context.Context, functionName, alias, version string) (string, error) {
	updateOut, err := d.lambda.UpdateAlias(ctx, &lambda.UpdateAliasInput{
		FunctionName:    aws.String(functionName),
		Name:            aws.String(alias),
		FunctionVersion: aws.String(version),
		RoutingConfig: &types.AliasRoutingConfiguration{
			AdditionalVersionWeights: map[string]float64{},
		},
	})

	if err == nil {
		return aws.ToString(updateOut.AliasArn), nil
	}

	var notFound *types.ResourceNotFoundException
	if !errors.As(err, &notFound) {
		return "", err
	}

	createOut, err := d.lambda.CreateAlias(ctx, &lambda.CreateAliasInput{
		FunctionName:    aws.String(functionName),
		Name:            aws.String(alias),
		FunctionVersion: aws.String(version),
	})
	if err != nil {
		return "", err
	}

	return aws.ToString(createOut.AliasArn), nil
}
