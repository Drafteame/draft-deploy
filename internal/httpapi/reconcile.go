package httpapi

import (
	"context"
	"fmt"
	"strings"
)

// LambdaCompletion finishes the aliases that the compiled HTTP definition
// references. It runs before the definition is reimported or promoted.
type LambdaCompletion func(context.Context, Desired) error

// Reconcile executes the HTTP controller contract in one fixed order. The
// callback is deliberately injected so the deployer can wait for Lambda
// workers without making the controller depend on their implementation.
func Reconcile(ctx context.Context, apiClient APIGatewayV2, permissions LambdaPermissions, desired Desired, revision string, completeLambdas LambdaCompletion) (ReconcileResult, error) {
	result := ReconcileResult{}
	if desired.APIID == "" && desired.Name == "" {
		return result, fmt.Errorf("HTTP API identity requires apiId or name")
	}

	observed, err := Observe(ctx, apiClient, desired)
	if err != nil {
		return result, fmt.Errorf("observing HTTP API: %w", err)
	}
	desired.APIID = observed.APIID
	result.APIID = observed.APIID
	result.PreviousDeploymentID = observed.ActiveDeployment

	if completeLambdas != nil {
		if err := completeLambdas(ctx, desired); err != nil {
			return result, fmt.Errorf("completing Lambda aliases before HTTP API promotion: %w", err)
		}
		result.LambdaAliasesCompleted = true
	}

	adopted, err := AdoptDefaultStage(ctx, apiClient, observed)
	if err != nil {
		result.PartialFailure = result.LambdaAliasesCompleted
		return result, fmt.Errorf("adopting HTTP API stage: %w", err)
	}
	observed = adopted

	if len(desired.Routes) > 0 && permissions == nil {
		result.PartialFailure = result.LambdaAliasesCompleted
		return result, fmt.Errorf("HTTP API routes require Lambda permissions client")
	}
	permissionKeys := map[string]struct{}{}
	for _, route := range desired.Routes {
		alias := routeAlias(route.FunctionARN)
		key := route.FunctionName + "\x00" + alias
		if _, exists := permissionKeys[key]; exists {
			continue
		}
		permissionKeys[key] = struct{}{}
		if err := EnsureLambdaPermission(ctx, permissions, route.FunctionName, alias, desired.APIID); err != nil {
			result.PartialFailure = result.LambdaAliasesCompleted
			return result, fmt.Errorf("ensuring permission for HTTP route %s: %w", route.Key, err)
		}
	}

	if err := ReimportApi(ctx, apiClient, desired, true); err != nil {
		result.PartialFailure = result.LambdaAliasesCompleted
		return result, fmt.Errorf("reimporting HTTP API definition: %w", err)
	}
	result.DefinitionReimported = true

	deployment, err := CreateAndPromote(ctx, apiClient, desired, observed, revision)
	deployment.DefinitionReimported = result.DefinitionReimported
	deployment.LambdaAliasesCompleted = result.LambdaAliasesCompleted
	deployment.PartialFailure = deployment.PartialFailure || result.PartialFailure
	return deployment, err
}

func routeAlias(functionARN string) string {
	parts := strings.Split(functionARN, ":")
	if len(parts) > 7 && parts[7] != "" {
		return parts[7]
	}
	return "live"
}
