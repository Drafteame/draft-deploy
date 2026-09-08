package httpapi

import "context"

// Observed is the controller's snapshot of one existing HTTP API and its
// default stage. It is deliberately independent from the AWS SDK.
type Observed struct {
	APIID              string
	Name               string
	Stage              string
	AutoDeploy         bool
	ActiveDeployment   string
	Routes             []ObservedRoute
	Integrations       []ObservedIntegration
	CORS               map[string]any
	CORSObserved       bool
	Metrics            *bool
	OwnershipConfirmed bool
}

type APISettingsReader interface {
	GetAPISettings(context.Context, string) (map[string]any, error)
}

type ObservedRoute struct {
	ID          string
	RouteKey    string
	Target      string
	Integration string
}

type ObservedIntegration struct {
	ID             string
	Type           string
	IntegrationURI string
	FunctionARN    string
}

// ReconcileResult distinguishes a changed API definition from a promoted
// stage. Lambda aliases may already have changed when the API promotion fails.
type ReconcileResult struct {
	APIID                  string
	PreviousDeploymentID   string
	NewDeploymentID        string
	DefinitionReimported   bool
	StagePromoted          bool
	LambdaAliasesCompleted bool
	PartialFailure         bool
}

type APIPage struct {
	Items []API
	Next  string
}

type API struct {
	ID   string
	Name string
}

type RoutePage struct {
	Items []ObservedRoute
	Next  string
}

// APIGatewayV2 contains only operations needed by the controller. Pagination
// is represented explicitly so readers cannot silently ignore continuation.
type APIGatewayV2 interface {
	ListAPIs(context.Context, string) (APIPage, error)
	GetStage(context.Context, string, string) (Observed, error)
	ListRoutes(context.Context, string, string) (RoutePage, error)
	GetIntegration(context.Context, string, string) (ObservedIntegration, error)
	UpdateStageAutoDeploy(context.Context, string, string, bool) error
	ReimportAPI(context.Context, string, []byte) ([]string, error)
	CreateDeployment(context.Context, string, string) (string, error)
	PromoteStage(context.Context, string, string, string) error
}

type DeploymentReadiness interface {
	WaitDeploymentReady(context.Context, string, string) error
}

type LambdaPermissions interface {
	GetAliasPolicy(context.Context, string, string) ([]byte, error)
	AddAPIGatewayPermission(context.Context, string, string, string, string) error
}
