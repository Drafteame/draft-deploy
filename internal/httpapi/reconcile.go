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

// Preflight performs the read-only API checks that must precede resource
// writes. Missing owned APIs are allowed; Reconcile creates them later.
func Preflight(ctx context.Context, client APIGatewayV2, desired Desired) (Desired, error) {
	if desired.APIID == "" {
		api, found, err := ResolveByName(ctx, client, desired.Name)
		if err != nil {
			return desired, err
		}
		if found {
			desired.APIID = api.ID
		}
	}
	if desired.Adopted && desired.APIID != "" {
		// An adopted API is checked before any function is deployed: the reimport
		// would drop what the PKL does not declare.
		observed, err := Observe(ctx, client, desired)
		if err != nil {
			return desired, fmt.Errorf("reading adopted HTTP API %s: %w", desired.APIID, err)
		}
		// The ledger is asked only when a live route would go, and at most once: the answer stays with the desired state.
		if _, _, lost := RouteDiff(desired, observed); !desired.AllowRouteRemoval && desired.Resolved == nil && desired.Owner != nil && len(lost) > 0 {
			res, err := desired.Owner(ctx, lost)
			if err != nil {
				return desired, fmt.Errorf("finding the deploy that declared the live routes of HTTP API %s: %w", observed.APIID, err)
			}
			desired.Resolved = &res
		}
		if err := CheckReimport(ctx, client, observed, desired); err != nil {
			return desired, err
		}
		desired.RoutesToRemove = RoutesToRemove(observed, desired)
	}
	if desired.Mapping != nil {
		if desired.Mapping.APIID == "" {
			desired.Mapping.APIID = desired.APIID
		}
		reader, ok := client.(APIMappingReader)
		if !ok {
			return desired, fmt.Errorf("mapping reader is unavailable")
		}
		if err := reader.GetDomain(ctx, desired.Mapping.DomainName); err != nil {
			return desired, err
		}
		for token := ""; ; {
			page, err := reader.ListAPIMappings(ctx, desired.Mapping.DomainName, token)
			if err != nil {
				return desired, err
			}
			for _, mapping := range page.Items {
				if mapping.Key == desired.Mapping.Key && (desired.Mapping.APIID == "" || CompareMapping(*desired.Mapping, &mapping) == MappingConflict) {
					return desired, fmt.Errorf("mapping key %q on %s already points to api %s stage=%q", mapping.Key, desired.Mapping.DomainName, DescribeAPI(ctx, client, mapping.APIID), mapping.Stage)
				}
			}
			if page.Next == "" {
				break
			}
			token = page.Next
		}
	}
	desired.Preflighted = true
	return desired, nil
}

func reconcile(ctx context.Context, apiClient APIGatewayV2, permissions LambdaPermissions, desired Desired, revision string, completeLambdas LambdaCompletion, logf LogFunc) (ReconcileResult, error) {
	result := ReconcileResult{}
	logfCall(logf, "HTTP API reconciliation starting api=%q name=%q stage=%q routes=%d", desired.APIID, desired.Name, desired.Stage, len(desired.Routes))
	if desired.APIID == "" && desired.Name == "" {
		return result, fmt.Errorf("HTTP API identity requires apiId or name")
	}
	if desired.APIID == "" {
		resolved, err := ensureAPI(ctx, apiClient, desired)
		if err != nil {
			return result, fmt.Errorf("ensuring HTTP API: %w", err)
		}
		desired.APIID = resolved
	}
	if desired.Mapping != nil && desired.Mapping.APIID == "" {
		desired.Mapping.APIID = desired.APIID
	}
	if desired.Owned {
		if stage, ok := apiClient.(APIStageEnsurer); ok {
			if err := stage.EnsureAPIStage(ctx, desired.APIID, desired.Stage); err != nil {
				return result, fmt.Errorf("ensuring HTTP API stage: %w", err)
			}
		}
	}

	observed, err := Observe(ctx, apiClient, desired)
	if err != nil {
		return result, fmt.Errorf("observing HTTP API: %w", err)
	}
	logfCall(logf, "HTTP API observed api=%s stage=%s deployment=%s routes=%d autoDeploy=%t", observed.APIID, observed.Stage, observed.ActiveDeployment, len(observed.Routes), observed.AutoDeploy)
	if err := CheckReimport(ctx, apiClient, observed, desired); err != nil {
		return result, err
	}
	if removed := RoutesToRemove(observed, desired); len(removed) > 0 {
		logfCall(logf, "HTTP API %s: --allow-route-removal: the reimport removes %d live route(s) the PKL does not declare: %s", observed.APIID, len(removed), strings.Join(removed, ", "))
	}
	desired.APIID = observed.APIID
	result.APIID = observed.APIID
	result.PreviousDeploymentID = observed.ActiveDeployment
	mappingMissing, err := validateMapping(ctx, apiClient, desired)
	if err != nil {
		return result, fmt.Errorf("validating HTTP API mapping: %w", err)
	}
	if desired.Mapping != nil && !mappingMissing {
		result.MappingCompleted = true
	}

	if completeLambdas != nil {
		if err := completeLambdas(ctx, desired); err != nil {
			return result, fmt.Errorf("completing Lambda aliases before HTTP API promotion: %w", err)
		}
		result.LambdaAliasesCompleted = true
		logfCall(logf, "HTTP Lambda aliases completed routes=%d", len(desired.Routes))
	}

	adopted, err := AdoptDefaultStage(ctx, apiClient, observed, desired.Owned)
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
	deployment.MappingCompleted = result.MappingCompleted
	deployment.PartialFailure = deployment.PartialFailure || result.PartialFailure
	if err != nil {
		return deployment, err
	}
	if desired.Mapping != nil && mappingMissing {
		writer, ok := apiClient.(APIMappingWriter)
		if !ok {
			deployment.PartialFailure = true
			return deployment, fmt.Errorf("HTTP API promoted but mapping %q was not created: mapping writer is unavailable", desired.Mapping.Key)
		}
		mappingID, createErr := writer.CreateAPIMapping(ctx, *desired.Mapping)
		if createErr != nil {
			deployment.PartialFailure = true
			return deployment, fmt.Errorf("HTTP API promoted but mapping %q was not created: %w", desired.Mapping.Key, createErr)
		}
		deployment.MappingCreated = true
		deployment.MappingCompleted = true
		logfCall(logf, "HTTP API mapping created domain=%s key=%s id=%s", desired.Mapping.DomainName, desired.Mapping.Key, mappingID)
	}
	logfCall(logf, "HTTP API reconciliation complete api=%s previous=%s new=%s promoted=%t partial=%t", deployment.APIID, deployment.PreviousDeploymentID, deployment.NewDeploymentID, deployment.StagePromoted, deployment.PartialFailure)
	return deployment, err
}

func ensureAPI(ctx context.Context, client APIGatewayV2, desired Desired) (string, error) {
	api, found, err := ResolveByName(ctx, client, desired.Name)
	if err != nil {
		return "", err
	}
	if found {
		return api.ID, nil
	}
	creator, ok := client.(APICreator)
	if !ok {
		return "", fmt.Errorf("HTTP API %q not found and client cannot create APIs", desired.Name)
	}
	api, err = creator.CreateAPI(ctx, desired.Name)
	if err != nil {
		return "", err
	}
	if api.ID == "" {
		return "", fmt.Errorf("created HTTP API %q without an ID", desired.Name)
	}
	return api.ID, nil
}

func validateMapping(ctx context.Context, apiClient APIGatewayV2, desired Desired) (bool, error) {
	if desired.Mapping == nil {
		return false, nil
	}
	reader, ok := apiClient.(APIMappingReader)
	if !ok {
		return false, fmt.Errorf("mapping reader is unavailable")
	}
	if _, err := apiClient.GetStage(ctx, desired.APIID, desired.Mapping.Stage); err != nil {
		return false, fmt.Errorf("stage %q: %w", desired.Mapping.Stage, err)
	}
	if err := reader.GetDomain(ctx, desired.Mapping.DomainName); err != nil {
		return false, fmt.Errorf("domain %q: %w", desired.Mapping.DomainName, err)
	}
	for token := ""; ; {
		page, err := reader.ListAPIMappings(ctx, desired.Mapping.DomainName, token)
		if err != nil {
			return false, fmt.Errorf("domain %q mappings: %w", desired.Mapping.DomainName, err)
		}
		for _, mapping := range page.Items {
			if mapping.Key != desired.Mapping.Key {
				continue
			}
			if CompareMapping(*desired.Mapping, &mapping) == MappingConflict {
				return false, fmt.Errorf("mapping key %q on %s already points to api %s stage=%q", mapping.Key, desired.Mapping.DomainName, DescribeAPI(ctx, apiClient, mapping.APIID), mapping.Stage)
			}
			return false, nil
		}
		if page.Next == "" {
			return true, nil
		}
		token = page.Next
	}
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
