package httpapi

import (
	"context"
	"testing"
)

type deploymentFake struct {
	calls                 []string
	createErr, promoteErr error
	active                string
	ready                 bool
}

func (*deploymentFake) ListAPIs(context.Context, string) (APIPage, error) { return APIPage{}, nil }
func (f *deploymentFake) GetStage(context.Context, string, string) (Observed, error) {
	return Observed{ActiveDeployment: f.active}, nil
}
func (*deploymentFake) ListRoutes(context.Context, string, string) (RoutePage, error) {
	return RoutePage{}, nil
}
func (*deploymentFake) GetIntegration(context.Context, string, string) (ObservedIntegration, error) {
	return ObservedIntegration{}, nil
}
func (*deploymentFake) UpdateStageAutoDeploy(context.Context, string, string, bool, string) error {
	return nil
}
func (*deploymentFake) ReimportAPI(context.Context, string, []byte) ([]string, error) {
	return nil, nil
}
func (f *deploymentFake) CreateDeployment(context.Context, string, string) (string, error) {
	f.calls = append(f.calls, "create")
	return "d-new", f.createErr
}
func (f *deploymentFake) PromoteStage(context.Context, string, string, string) error {
	f.calls = append(f.calls, "promote")
	f.active = "d-new"
	return f.promoteErr
}
func (f *deploymentFake) WaitDeploymentReady(context.Context, string, string) error {
	f.calls = append(f.calls, "ready")
	return nil
}

func TestCreateAndPromoteOrdersReadyBeforePromotion(t *testing.T) {
	fake := &deploymentFake{}
	result, err := CreateAndPromote(context.Background(), fake, Desired{APIID: "api-1", Hash: "hash"}, Observed{Stage: "$default", ActiveDeployment: "d-old"}, "rev-1")
	if err != nil {
		t.Fatal(err)
	}
	if result.PreviousDeploymentID != "d-old" || result.NewDeploymentID != "d-new" || !result.StagePromoted {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(fake.calls) != 3 || fake.calls[0] != "create" || fake.calls[1] != "ready" || fake.calls[2] != "promote" {
		t.Fatalf("calls = %v", fake.calls)
	}
}

func TestCreateAndPromoteRequiresRevision(t *testing.T) {
	_, err := CreateAndPromote(context.Background(), &deploymentFake{}, Desired{APIID: "api-1"}, Observed{Stage: "$default"}, "")
	if err == nil {
		t.Fatal("expected missing revision error")
	}
}

func TestCreateAndPromoteReportsPartialPromotionFailure(t *testing.T) {
	fake := &deploymentFake{promoteErr: context.DeadlineExceeded}
	result, err := CreateAndPromote(context.Background(), fake, Desired{APIID: "api-1", Hash: "hash"}, Observed{Stage: "$default", ActiveDeployment: "d-old"}, "rev-1")
	if err == nil || !result.PartialFailure || result.PreviousDeploymentID != "d-old" || result.NewDeploymentID != "d-new" {
		t.Fatalf("unexpected failure: result=%+v err=%v", result, err)
	}
}
