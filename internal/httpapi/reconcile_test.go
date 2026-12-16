package httpapi

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type reconcileFake struct {
	stage      Observed
	order      []string
	mappings   []ObservedMapping
	mappingErr error
	createErr  error
	created    []MappingSpec
}

func (f *reconcileFake) GetDomain(context.Context, string) error {
	f.order = append(f.order, "get-domain")
	return f.mappingErr
}
func (f *reconcileFake) ListAPIMappings(context.Context, string, string) (MappingPage, error) {
	f.order = append(f.order, "list-mappings")
	return MappingPage{Items: f.mappings}, f.mappingErr
}
func (f *reconcileFake) CreateAPIMapping(_ context.Context, mapping MappingSpec) (string, error) {
	f.order = append(f.order, "create-mapping")
	f.created = append(f.created, mapping)
	return "mapping-1", f.createErr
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
func (f *reconcileFake) UpdateStageAutoDeploy(context.Context, string, string, bool, string) error {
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

type firstDeployFake struct {
	reconcileFake
	createdAPI bool
}

func (f *firstDeployFake) ListAPIs(context.Context, string) (APIPage, error) {
	if !f.createdAPI {
		return APIPage{}, nil
	}
	return APIPage{Items: []API{{ID: "api-new", Name: "orders-dev-http", ManagedBy: config.ManagedBy}}}, nil
}

func (f *firstDeployFake) CreateAPI(_ context.Context, name string) (API, error) {
	f.createdAPI = true
	f.stage = Observed{APIID: "api-new", Name: name, Stage: string(DefaultStage)}
	return API{ID: "api-new", Name: name, ManagedBy: config.ManagedBy}, nil
}

func (f *firstDeployFake) EnsureAPIStage(_ context.Context, apiID, stage string) error {
	f.stage.APIID, f.stage.Stage = apiID, stage
	return nil
}

func (f *firstDeployFake) CreateAPIMapping(ctx context.Context, mapping MappingSpec) (string, error) {
	f.mappings = append(f.mappings, ObservedMapping{Key: mapping.Key, APIID: mapping.APIID, Stage: mapping.Stage})
	return f.reconcileFake.CreateAPIMapping(ctx, mapping)
}

func TestNewOwnedAPICompletesFirstDeployAndRepeatsWithoutDuplicateMapping(t *testing.T) {
	fake := &firstDeployFake{}
	factory := func() Desired {
		return Desired{Owned: true, Name: "orders-dev-http", Stage: string(DefaultStage), Mapping: &MappingSpec{DomainName: "api.dev.example", Key: "orders", Stage: string(DefaultStage)}, OpenAPI: []byte(`{}`), Hash: "hash"}
	}
	for attempt := 0; attempt < 2; attempt++ {
		desired, err := Preflight(context.Background(), fake, factory())
		if err != nil {
			t.Fatalf("preflight attempt %d: %v", attempt+1, err)
		}
		result, err := Reconcile(context.Background(), fake, fake, desired, "rev-1", nil)
		if err != nil || !result.StagePromoted || result.APIID != "api-new" {
			t.Fatalf("attempt %d result=%+v err=%v", attempt+1, result, err)
		}
	}
	if len(fake.created) != 1 || fake.created[0].APIID != "api-new" {
		t.Fatalf("mappings=%+v", fake.created)
	}
}

func TestPreflightRejectsUnownedNamedAPI(t *testing.T) {
	fake := &reconcileFake{stage: Observed{APIID: "api-1", Name: "dev-orders"}}
	_, err := Preflight(context.Background(), fake, Desired{Name: "dev-orders"})
	if err == nil || !strings.Contains(err.Error(), "not managed") {
		t.Fatalf("err=%v, want ownership conflict", err)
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

func mappingDesired() Desired {
	return Desired{APIID: "api-1", Name: "test", Stage: "$default", Mapping: &MappingSpec{DomainName: "api.dev.example", Key: "platform-test", APIID: "api-1", Stage: "$default"}}
}

func TestReconcileCreatesMissingMappingAfterPromotion(t *testing.T) {
	fake := &reconcileFake{stage: Observed{APIID: "api-1", Name: "test", Stage: "$default", ActiveDeployment: "dep-old"}}
	result, err := Reconcile(context.Background(), fake, fake, mappingDesired(), "rev-1", nil)
	if err != nil || !result.StagePromoted || !result.MappingCreated || !result.MappingCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if got := fake.order[len(fake.order)-1]; got != "create-mapping" {
		t.Fatalf("last operation = %q, order=%v", got, fake.order)
	}
}

func TestReconcileDoesNotWriteMatchingMapping(t *testing.T) {
	fake := &reconcileFake{stage: Observed{APIID: "api-1", Name: "test", Stage: "$default", ActiveDeployment: "dep-old"}, mappings: []ObservedMapping{{Key: "platform-test", APIID: "api-1", Stage: "$default"}}}
	result, err := Reconcile(context.Background(), fake, fake, mappingDesired(), "rev-1", nil)
	if err != nil || !result.MappingCompleted || result.MappingCreated || len(fake.created) != 0 {
		t.Fatalf("result=%+v created=%#v err=%v", result, fake.created, err)
	}
}

func TestReconcileRejectsMappingConflictBeforeLambdas(t *testing.T) {
	fake := &reconcileFake{stage: Observed{APIID: "api-1", Name: "test", Stage: "$default"}, mappings: []ObservedMapping{{Key: "platform-test", APIID: "api-2", Stage: "$default"}}}
	completed := false
	_, err := Reconcile(context.Background(), fake, fake, mappingDesired(), "rev-1", func(context.Context, Desired) error { completed = true; return nil })
	if err == nil || completed || len(fake.created) != 0 || !strings.Contains(err.Error(), "already points") {
		t.Fatalf("err=%v completed=%t created=%#v", err, completed, fake.created)
	}
}

func TestReconcileReportsMappingCreationFailureAfterPromotion(t *testing.T) {
	fake := &reconcileFake{stage: Observed{APIID: "api-1", Name: "test", Stage: "$default", ActiveDeployment: "dep-old"}, createErr: context.DeadlineExceeded}
	result, err := Reconcile(context.Background(), fake, fake, mappingDesired(), "rev-1", nil)
	if err == nil || !result.StagePromoted || !result.PartialFailure || result.MappingCompleted || !strings.Contains(err.Error(), "promoted but mapping") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

// apiNamesFake adds GetAPI to the Preflight fake: the owner of a taken mapping key is named in the error.
type apiNamesFake struct {
	*firstDeployFake
	names   map[string]string
	getErr  error
	lookups []string
}

func (f *apiNamesFake) GetAPI(_ context.Context, id string) (API, error) {
	f.lookups = append(f.lookups, id)
	if f.getErr != nil {
		return API{}, f.getErr
	}
	return API{ID: id, Name: f.names[id]}, nil
}

func takenKeyDesired() Desired {
	return Desired{Owned: true, Name: "orders-dev-http", Stage: string(DefaultStage), Mapping: &MappingSpec{DomainName: "api-origin.dev.example", Key: "orders", Stage: string(DefaultStage)}}
}

// A key held by another API refuses the deploy in the read only preflight, with the key, the domain and the owner by id and name,
// and nothing but reads reached the API (no create, no mapping, no reimport).
func TestPreflightMappingConflictNamesTheKeyAndTheOwningAPI(t *testing.T) {
	for name, tc := range map[string]struct {
		fake *apiNamesFake
		want string
	}{
		"name resolved":   {&apiNamesFake{firstDeployFake: &firstDeployFake{reconcileFake: reconcileFake{mappings: []ObservedMapping{{Key: "orders", APIID: "api-other", Stage: "$default"}}}}, names: map[string]string{"api-other": "dev-orders-legacy"}}, `api api-other (dev-orders-legacy)`},
		"name unreadable": {&apiNamesFake{firstDeployFake: &firstDeployFake{reconcileFake: reconcileFake{mappings: []ObservedMapping{{Key: "orders", APIID: "api-other", Stage: "$default"}}}}, getErr: context.DeadlineExceeded}, `api api-other stage=`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Preflight(context.Background(), tc.fake, takenKeyDesired())
			if err == nil {
				t.Fatal("a taken mapping key must refuse the deploy")
			}
			for _, part := range []string{`mapping key "orders"`, "api-origin.dev.example", tc.want} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q lacks %q", err, part)
				}
			}
			for _, op := range tc.fake.order {
				if op == "create-mapping" || op == "reimport" || op == "create-deployment" || op == "promote" {
					t.Errorf("preflight wrote: %v", tc.fake.order)
				}
			}
			if tc.fake.createdAPI {
				t.Error("the owned API was created before the conflict was found")
			}
		})
	}
}

// The same key already pointing at this very API is not a conflict.
func TestPreflightKeyOfTheSameAPIIsNotAConflict(t *testing.T) {
	fake := &apiNamesFake{firstDeployFake: &firstDeployFake{reconcileFake: reconcileFake{mappings: []ObservedMapping{{Key: "orders", APIID: "api-new", Stage: "$default"}}}, createdAPI: true}}
	if _, err := Preflight(context.Background(), fake, takenKeyDesired()); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestDescribeAPIIsBestEffort(t *testing.T) {
	ctx := context.Background()
	named := &apiNamesFake{firstDeployFake: &firstDeployFake{}, names: map[string]string{"api-1": "dev-orders"}}
	if got := DescribeAPI(ctx, named, "api-1"); got != "api-1 (dev-orders)" {
		t.Errorf("named = %q", got)
	}
	if got := DescribeAPI(ctx, &apiNamesFake{firstDeployFake: &firstDeployFake{}, getErr: context.Canceled}, "api-1"); got != "api-1" {
		t.Errorf("read error = %q, want the id alone", got)
	}
	if got := DescribeAPI(ctx, &reconcileFake{}, "api-1"); got != "api-1" {
		t.Errorf("client without GetAPI = %q, want the id alone", got)
	}
	if got := DescribeAPI(ctx, named, ""); got != "" {
		t.Errorf("empty id = %q", got)
	}
}
