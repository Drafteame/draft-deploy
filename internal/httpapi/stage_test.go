package httpapi

import (
	"context"
	"testing"
)

type stageFake struct {
	updated      bool
	observed     Observed
	sentDeployed []string
}

func (f *stageFake) ListAPIs(context.Context, string) (APIPage, error) { return APIPage{}, nil }
func (f *stageFake) GetStage(context.Context, string, string) (Observed, error) {
	f.observed.AutoDeploy = f.updated
	return f.observed, nil
}
func (*stageFake) ListRoutes(context.Context, string, string) (RoutePage, error) {
	return RoutePage{}, nil
}
func (*stageFake) GetIntegration(context.Context, string, string) (ObservedIntegration, error) {
	return ObservedIntegration{}, nil
}
func (f *stageFake) UpdateStageAutoDeploy(_ context.Context, _, _ string, _ bool, deploymentID string) error {
	f.sentDeployed = append(f.sentDeployed, deploymentID)
	f.updated = false
	return nil
}
func (*stageFake) ReimportAPI(context.Context, string, []byte) ([]string, error)    { return nil, nil }
func (*stageFake) CreateDeployment(context.Context, string, string) (string, error) { return "", nil }
func (*stageFake) PromoteStage(context.Context, string, string, string) error       { return nil }

func TestAdoptDefaultStageDisablesAutoDeployWithoutChangingDeployment(t *testing.T) {
	fake := &stageFake{updated: true, observed: Observed{APIID: "api-1", Stage: "$default", ActiveDeployment: "d-1", AutoDeploy: true}}
	got, err := AdoptDefaultStage(context.Background(), fake, fake.observed, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.AutoDeploy || got.ActiveDeployment != "d-1" {
		t.Fatalf("unexpected adopted stage: %+v", got)
	}
}

// API Gateway refuses AutoDeploy=false on a stage that serves a deployment unless the call names it
// (UpdateStage BadRequestException on a Serverless-created $default stage).
func TestAdoptDefaultStageSendsTheObservedDeploymentWithAutoDeployOff(t *testing.T) {
	fake := &stageFake{updated: true, observed: Observed{APIID: "api-1", Stage: "$default", ActiveDeployment: "zopyn9", AutoDeploy: true}}
	if _, err := AdoptDefaultStage(context.Background(), fake, fake.observed, false); err != nil {
		t.Fatal(err)
	}
	if len(fake.sentDeployed) != 1 || fake.sentDeployed[0] != "zopyn9" {
		t.Fatalf("deployments sent = %v", fake.sentDeployed)
	}
}

func TestAdoptDefaultStageWithNoDeploymentSendsNone(t *testing.T) {
	fake := &stageFake{updated: true, observed: Observed{APIID: "api-1", Stage: "$default", AutoDeploy: true}}
	if _, err := AdoptDefaultStage(context.Background(), fake, fake.observed, true); err != nil {
		t.Fatal(err)
	}
	if len(fake.sentDeployed) != 1 || fake.sentDeployed[0] != "" {
		t.Fatalf("deployments sent = %v", fake.sentDeployed)
	}
}

func TestAdoptDefaultStageRejectsMissingDeployment(t *testing.T) {
	_, err := AdoptDefaultStage(context.Background(), &stageFake{}, Observed{APIID: "api-1", Stage: "$default"}, false)
	if err == nil {
		t.Fatal("expected missing deployment error")
	}
}

func TestAdoptDefaultStageAllowsFirstDeploymentForOwnedAPI(t *testing.T) {
	got, err := AdoptDefaultStage(context.Background(), &stageFake{}, Observed{APIID: "api-1", Stage: "$default"}, true)
	if err != nil || got.APIID != "api-1" || got.ActiveDeployment != "" {
		t.Fatalf("stage=%+v err=%v", got, err)
	}
}
