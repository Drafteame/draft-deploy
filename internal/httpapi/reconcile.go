package httpapi

import (
	"context"
	"fmt"
	"strings"
)

// LambdaCompletion finishes the aliases that the compiled HTTP definition
// references. It runs before the definition is reimported or promoted.
type LambdaCompletion func(context.Context, Desired) error
type LogFunc func(string, ...any)

// Reconcile executes the HTTP controller contract in one fixed order. The
// callback is deliberately injected so the deployer can wait for Lambda
// workers without making the controller depend on their implementation.
func Reconcile(ctx context.Context, apiClient APIGatewayV2, permissions LambdaPermissions, desired Desired, revision string, completeLambdas LambdaCompletion) (ReconcileResult, error) {
	return reconcile(ctx, apiClient, permissions, desired, revision, completeLambdas, nil)
}

// ReconcileWithLogger is the operational variant used by the deploy command.
// Logging is injected so controller tests do not depend on a global logger.
func ReconcileWithLogger(ctx context.Context, apiClient APIGatewayV2, permissions LambdaPermissions, desired Desired, revision string, completeLambdas LambdaCompletion, logf LogFunc) (ReconcileResult, error) {
	return reconcile(ctx, apiClient, permissions, desired, revision, completeLambdas, logf)
}

func reconcile(ctx context.Context, apiClient APIGatewayV2, permissions LambdaPermissions, desired Desired, revision string, completeLambdas LambdaCompletion, logf LogFunc) (ReconcileResult, error) {
	result := ReconcileResult{}
	logfCall(logf, "HTTP API reconciliation starting api=%q name=%q stage=%q routes=%d", desired.APIID, desired.Name, desired.Stage, len(desired.Routes))
	if desired.APIID == "" && desired.Name == "" {
		return result, fmt.Errorf("HTTP API identity requires apiId or name")
	}

	observed, err := Observe(ctx, apiClient, desired)
	if err != nil {
		return result, fmt.Errorf("observing HTTP API: %w", err)
	}
	logfCall(logf, "HTTP API observed api=%s stage=%s deployment=%s routes=%d autoDeploy=%t", observed.APIID, observed.Stage, observed.ActiveDeployment, len(observed.Routes), observed.AutoDeploy)
	desired.APIID = observed.APIID
	result.APIID = observed.APIID
	result.PreviousDeploymentID = observed.ActiveDeployment

	if completeLambdas != nil {
		if err := completeLambdas(ctx, desired); err != nil {
			return result, fmt.Errorf("completing Lambda aliases before HTTP API promotion: %w", err)
		}
		result.LambdaAliasesCompleted = true
		logfCall(logf, "HTTP Lambda aliases completed routes=%d", len(desired.Routes))
	}

	adopted, err := AdoptDefaultStage(ctx, apiClient, observed)
	if err != nil {
		result.PartialFailure = result.LambdaAliasesCompleted
		return result, fmt.Errorf("adopting HTTP API stage: %w", err)
	}
	observed = adopted
	logfCall(logf, "HTTP API stage adopted api=%s stage=%s autoDeploy=%t deployment=%s", observed.APIID, observed.Stage, observed.AutoDeploy, observed.ActiveDeployment)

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
		if err := EnsureLambdaPermission(ctx, permissions, route.FunctionName, alias, desired.APIID, desired.Region, desired.AccountID); err != nil {
			result.PartialFailure = result.LambdaAliasesCompleted
			return result, fmt.Errorf("ensuring permission for HTTP route %s: %w", route.Key, err)
		}
	}
	logfCall(logf, "HTTP Lambda permissions ensured api=%s uniqueTargets=%d", desired.APIID, len(permissionKeys))

	if err := ReimportApi(ctx, apiClient, desired, true); err != nil {
		result.PartialFailure = result.LambdaAliasesCompleted
		return result, fmt.Errorf("reimporting HTTP API definition: %w", err)
	}
	result.DefinitionReimported = true
	logfCall(logf, "HTTP API definition reimported api=%s hash=%s", desired.APIID, desired.Hash)

	deployment, err := CreateAndPromote(ctx, apiClient, desired, observed, revision)
	deployment.DefinitionReimported = result.DefinitionReimported
	deployment.LambdaAliasesCompleted = result.LambdaAliasesCompleted
	deployment.PartialFailure = deployment.PartialFailure || result.PartialFailure
	logfCall(logf, "HTTP API reconciliation complete api=%s previous=%s new=%s promoted=%t partial=%t", deployment.APIID, deployment.PreviousDeploymentID, deployment.NewDeploymentID, deployment.StagePromoted, deployment.PartialFailure)
	return deployment, err
}

func logfCall(logf LogFunc, format string, args ...any) {
	if logf != nil {
		logf(format, args...)
	}
}

func routeAlias(functionARN string) string {
	parts := strings.Split(functionARN, ":")
	if len(parts) > 7 && parts[7] != "" {
		return parts[7]
	}
	return "live"
}
