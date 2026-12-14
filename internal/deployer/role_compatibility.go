package deployer

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type RoleObservation struct {
	FunctionName string
	Alias        string
	LiveVersion  string
	CurrentRole  string
	SplitAlias   bool
	// Weights are the additional version weights of the alias while it splits traffic (version to share of the traffic, 0 to 1).
	Weights     map[string]float64
	Exists      bool
	AliasExists bool
}

type RoleCompatibilityError struct {
	FunctionName string
	Alias        string
	LiveVersion  string
	CurrentRole  string
	DesiredRole  string
	SplitAlias   bool
}

func (e RoleCompatibilityError) Error() string {
	if e.SplitAlias {
		return fmt.Sprintf("%s: alias %s already splits traffic; gradual rollout is blocked", e.FunctionName, e.Alias)
	}
	return fmt.Sprintf("%s: execution role change is not supported during gradual rollout\nAlias: %s → version %s\nCurrent: %s\nDesired: %s", e.FunctionName, e.Alias, e.LiveVersion, e.CurrentRole, e.DesiredRole)
}

// Split says where the alias stands for the outcome: From is the version the traffic comes from, To the version the alias points to and
// Percent its share. A rollout move points the alias at the NEW version and leaves the rest on the previous one (the additional
// weight), so the share of the new version is what the additional versions leave.
func (o RoleObservation) Split() (from, to string, percent int) {
	if !o.SplitAlias {
		return o.LiveVersion, "", 0
	}
	var rest float64
	for v, w := range o.Weights {
		rest += w
		if from == "" || w > o.Weights[from] {
			from = v
		}
	}
	return from, o.LiveVersion, int(math.Round((1 - rest) * 100))
}

func CheckRoleCompatibility(desired config.ResolvedFunction, observed RoleObservation) error {
	if !observed.Exists || !observed.AliasExists {
		return nil
	}
	if observed.SplitAlias {
		return RoleCompatibilityError{FunctionName: desired.AWSName, Alias: desired.Alias, SplitAlias: true}
	}
	if observed.LiveVersion == "" || observed.CurrentRole == "" {
		return fmt.Errorf("%s: cannot verify execution role for alias %s", desired.AWSName, desired.Alias)
	}
	if observed.CurrentRole != desired.Role {
		return RoleCompatibilityError{
			FunctionName: desired.AWSName,
			Alias:        desired.Alias,
			LiveVersion:  observed.LiveVersion,
			CurrentRole:  observed.CurrentRole,
			DesiredRole:  desired.Role,
		}
	}
	return nil
}

func (d *Deployer) ObserveRole(ctx context.Context, functionName, alias string) (RoleObservation, error) {
	if _, err := d.lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(functionName)}); err != nil {
		var notFound *types.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return RoleObservation{}, nil
		}
		return RoleObservation{}, fmt.Errorf("reading function %s: %w", functionName, err)
	}

	result := RoleObservation{FunctionName: functionName, Alias: alias, Exists: true}
	if alias == "" {
		return result, nil
	}
	aliasOutput, err := d.lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(functionName), Name: aws.String(alias)})
	if err != nil {
		var notFound *types.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return result, nil
		}
		return RoleObservation{}, fmt.Errorf("reading alias %s for function %s: %w", alias, functionName, err)
	}
	result.AliasExists = true
	result.LiveVersion = aws.ToString(aliasOutput.FunctionVersion)
	result.SplitAlias = aliasOutput.RoutingConfig != nil && len(aliasOutput.RoutingConfig.AdditionalVersionWeights) > 0
	if result.SplitAlias {
		result.Weights = aliasOutput.RoutingConfig.AdditionalVersionWeights
	}
	if result.LiveVersion == "" {
		return RoleObservation{}, fmt.Errorf("alias %s for function %s has no published version", alias, functionName)
	}
	version, err := d.lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(functionName), Qualifier: aws.String(result.LiveVersion)})
	if err != nil {
		return RoleObservation{}, fmt.Errorf("reading version %s of function %s: %w", result.LiveVersion, functionName, err)
	}
	if version.Configuration == nil || version.Configuration.Role == nil {
		return RoleObservation{}, fmt.Errorf("version %s of function %s returned no execution role", result.LiveVersion, functionName)
	}
	result.CurrentRole = aws.ToString(version.Configuration.Role)
	return result, nil
}
