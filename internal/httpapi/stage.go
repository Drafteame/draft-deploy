package httpapi

import (
	"context"
	"fmt"
)

// AdoptDefaultStage makes the existing default stage manual without changing
// the deployment it currently serves. The active deployment is sent together with
// AutoDeploy=false, the same shape PromoteStage uses; a stage with no deployment
// (a first deployment of an owned API) gets AutoDeploy=false alone.
func AdoptDefaultStage(ctx context.Context, client APIGatewayV2, observed Observed, allowEmptyDeployment bool) (Observed, error) {
	if observed.APIID == "" {
		return Observed{}, fmt.Errorf("cannot adopt stage without API ID")
	}
	if observed.Stage == "" {
		observed.Stage = string(DefaultStage)
	}
	if observed.ActiveDeployment == "" && !allowEmptyDeployment {
		return Observed{}, fmt.Errorf("API %s stage %s has no active deployment", observed.APIID, observed.Stage)
	}
	if observed.AutoDeploy {
		if err := client.UpdateStageAutoDeploy(ctx, observed.APIID, observed.Stage, false, observed.ActiveDeployment); err != nil {
			return Observed{}, fmt.Errorf("disabling auto deploy for API %s stage %s: %w", observed.APIID, observed.Stage, err)
		}
		updated, err := client.GetStage(ctx, observed.APIID, observed.Stage)
		if err != nil {
			return Observed{}, fmt.Errorf("verifying manual stage adoption: %w", err)
		}
		if updated.AutoDeploy {
			return Observed{}, fmt.Errorf("API %s stage %s remains auto deploy", observed.APIID, observed.Stage)
		}
		if updated.ActiveDeployment == "" && !allowEmptyDeployment {
			return Observed{}, fmt.Errorf("API %s stage %s lost its active deployment", observed.APIID, observed.Stage)
		}
		return updated, nil
	}
	return observed, nil
}
