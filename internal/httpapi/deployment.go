package httpapi

import (
	"context"
	"fmt"
)

// CreateAndPromote creates a ready deployment and only then moves the default
// stage. The caller supplies the revision; this function never invents one.
func CreateAndPromote(ctx context.Context, client APIGatewayV2, desired Desired, observed Observed, revision string) (ReconcileResult, error) {
	result := ReconcileResult{
		APIID:                desired.APIID,
		PreviousDeploymentID: observed.ActiveDeployment,
	}
	if revision == "" {
		return result, fmt.Errorf("cannot create API deployment without a revision")
	}
	description := fmt.Sprintf("revision=%s openapi=%s", revision, desired.Hash)
	deploymentID, err := client.CreateDeployment(ctx, desired.APIID, description)
	if err != nil {
		return result, fmt.Errorf("creating deployment for API %s: %w", desired.APIID, err)
	}
	result.NewDeploymentID = deploymentID
	if waiter, ok := client.(DeploymentReadiness); ok {
		if err := waiter.WaitDeploymentReady(ctx, desired.APIID, deploymentID); err != nil {
			return result, fmt.Errorf("waiting for deployment %s: %w", deploymentID, err)
		}
	}
	if err := client.PromoteStage(ctx, desired.APIID, observed.Stage, deploymentID); err != nil {
		result.PartialFailure = true
		if current, readErr := client.GetStage(ctx, desired.APIID, observed.Stage); readErr == nil {
			result.StagePromoted = current.ActiveDeployment == deploymentID
		}
		return result, fmt.Errorf("promoting API %s stage %s (previous=%s new=%s): %w", desired.APIID, observed.Stage, observed.ActiveDeployment, deploymentID, err)
	}
	result.StagePromoted = true
	return result, nil
}
