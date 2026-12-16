package httpapi

import (
	"context"
	"fmt"
)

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
	// AuthorizationType is the live route authorization (NONE, AWS_IAM, JWT,
	// CUSTOM). Empty is read as NONE. AuthorizerID is set when an authorizer
	// guards the route.
	AuthorizationType string
	AuthorizerID      string
}

// ObservedAuthorizer is one live authorizer of an HTTP API.
type ObservedAuthorizer struct {
	ID   string
	Name string
	Type string
}

type AuthorizerPage struct {
	Items []ObservedAuthorizer
	Next  string
}

// AuthorizerReader lists the authorizers of an API. The reimport guard needs it
// for every adopted API and fails closed when the client cannot read them.
type AuthorizerReader interface {
	ListAuthorizers(context.Context, string, string) (AuthorizerPage, error)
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
	MappingCreated         bool
	MappingCompleted       bool
}

// ObservedMapping is the read-only state needed to classify a mapping.
type ObservedMapping struct {
	ID         string
	DomainName string
	Key        string
	APIID      string
	Stage      string
	// APIName is the name of the API the mapping points to, when something that reports a conflict has looked it up
	// (DescribeAPI); empty otherwise.
	APIName string
}

type MappingPage struct {
	Items []ObservedMapping
	Next  string
}

// APIMappingReader is read-only by design. Domain resources are expected to
// exist before a mapping is considered.
type APIMappingReader interface {
	GetDomain(context.Context, string) error
	ListAPIMappings(context.Context, string, string) (MappingPage, error)
}

type APIMappingWriter interface {
	CreateAPIMapping(context.Context, MappingSpec) (string, error)
}

type MappingDecision string

const (
	MappingCreate   MappingDecision = "CREATE"
	MappingNoop     MappingDecision = "NOOP"
	MappingConflict MappingDecision = "CONFLICT"
)

// CompareMapping deliberately has no update or delete outcome in this PR.
func CompareMapping(desired MappingSpec, observed *ObservedMapping) MappingDecision {
	if observed == nil {
		return MappingCreate
	}
	if observed.Key == desired.Key && observed.APIID == desired.APIID && observed.Stage == desired.Stage {
		return MappingNoop
	}
	return MappingConflict
}

type APIPage struct {
	Items []API
	Next  string
}

type API struct {
	ID        string
	Name      string
	ManagedBy string
}

// APIGetter reads one API by id. A client may offer it so a message can name an API (DescribeAPI).
type APIGetter interface {
	GetAPI(context.Context, string) (API, error)
}

// DescribeAPI names an API for a message: "<id> (<name>)", or only the id when the client cannot read it or the read
// fails. It is best effort and read only: the name never decides anything.
func DescribeAPI(ctx context.Context, client any, id string) string {
	getter, ok := client.(APIGetter)
	if !ok || id == "" {
		return id
	}
	api, err := getter.GetAPI(ctx, id)
	if err != nil || api.Name == "" {
		return id
	}
	return fmt.Sprintf("%s (%s)", id, api.Name)
}

type APICreator interface {
	CreateAPI(context.Context, string) (API, error)
}

type APIStageEnsurer interface {
	EnsureAPIStage(context.Context, string, string) error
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
	UpdateStageAutoDeploy(context.Context, string, string, bool, string) error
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
