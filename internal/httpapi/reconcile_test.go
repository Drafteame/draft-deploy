package httpapi

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

type reconcileFake struct {
	stage Observed
	order []string
}

func (f *reconcileFake) ListAPIs(context.Context, string) (APIPage, error) {
	f.order = append(f.order, "list-apis")
	return APIPage{Items: []API{{ID: f.stage.APIID, Name: f.stage.Name}}}, nil
}
func (f *reconcileFake) GetStage(context.Context, string, string) (Observed, error) {
	f.order = append(f.order, "get-stage")
	return f.stage, nil
}
func (f *reconcileFake) ListRoutes(context.Context, string, string) (RoutePage, error) {
	f.order = append(f.order, "list-routes")
	return RoutePage{}, nil
}
func (f *reconcileFake) GetIntegration(context.Context, string, string) (ObservedIntegration, error) {
	f.order = append(f.order, "get-integration")
	return ObservedIntegration{}, nil
}
func (f *reconcileFake) UpdateStageAutoDeploy(context.Context, string, string, bool) error {
	f.order = append(f.order, "disable-autodeploy")
	f.stage.AutoDeploy = false
	return nil
}
func (f *reconcileFake) ReimportAPI(context.Context, string, []byte) ([]string, error) {
	f.order = append(f.order, "reimport")
	return nil, nil
}
func (f *reconcileFake) CreateDeployment(context.Context, string, string) (string, error) {
	f.order = append(f.order, "create-deployment")
	return "dep-new", nil
}
func (f *reconcileFake) PromoteStage(context.Context, string, string, string) error {
	f.order = append(f.order, "promote")
	f.stage.ActiveDeployment = "dep-new"
	return nil
}
func (f *reconcileFake) GetAliasPolicy(context.Context, string, string) ([]byte, error) {
	f.order = append(f.order, "get-policy")
	return json.Marshal(map[string]any{"Statement": []any{}})
}
func (f *reconcileFake) AddAPIGatewayPermission(context.Context, string, string, string, string) error {
	f.order = append(f.order, "add-permission")
	return nil
}

func TestReconcileRunsContractOrder(t *testing.T) {
	fake := &reconcileFake{stage: Observed{APIID: "api-1", Name: "test", Stage: "$default", AutoDeploy: true, ActiveDeployment: "dep-old"}}
	desired := Desired{APIID: "api-1", Name: "test", Routes: []Route{
		{Key: "GET /", FunctionName: "handler", FunctionARN: "arn:aws:lambda:us-east-1:123:function:handler:live"},
		{Key: "POST /", FunctionName: "handler", FunctionARN: "arn:aws:lambda:us-east-1:123:function:handler:live"},
	}, OpenAPI: []byte(`{}`), Hash: "hash"}

	result, err := Reconcile(context.Background(), fake, fake, desired, "rev-1", func(context.Context, Desired) error {
		fake.order = append(fake.order, "complete-lambdas")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"list-apis", "get-stage", "list-routes", "complete-lambdas", "disable-autodeploy", "get-stage", "get-policy", "add-permission", "reimport", "create-deployment", "promote"}
	if !reflect.DeepEqual(fake.order, want) {
		t.Fatalf("order = %v, want %v", fake.order, want)
	}
	if !result.StagePromoted || !result.DefinitionReimported || result.PreviousDeploymentID != "dep-old" || result.NewDeploymentID != "dep-new" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestReconcileReportsPartialFailureAfterLambdaCompletion(t *testing.T) {
	fake := &reconcileFake{stage: Observed{APIID: "api-1", Name: "test", Stage: "$default", ActiveDeployment: "dep-old"}}
	result, err := Reconcile(context.Background(), fake, fake, Desired{APIID: "api-1", Name: "test"}, "rev-1", func(context.Context, Desired) error {
		return context.Canceled
	})
	if err == nil || result.LambdaAliasesCompleted || result.PartialFailure {
		t.Fatalf("unexpected result/error: %+v, %v", result, err)
	}
}
