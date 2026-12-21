package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	awsutil "github.com/Drafteame/draft-deploy/internal/pkg/aws"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	apigatewaytypes "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
)

const (
	deploymentPollEvery = time.Second
	deploymentPollLimit = 2 * time.Minute
)

// AWSClient adapts the AWS SDK clients to the SDK-independent controller
// contract. The controller remains testable without credentials or AWS calls.
type AWSClient struct {
	api *apigatewayv2.Client
	// readOpts are the options of every READ: the recoverable deploy builds the config with the SDK retryer off (its writes
	// are the engine's to repeat), and these put the standard read retryer back per call, so a throttled read waits and
	// tries again instead of failing the step.
	readOpts []func(*apigatewayv2.Options)
	lambda   LambdaPermissionAPI
	region   string
	account  string
}

// LambdaPermissionAPI is the part of Lambda the adapter uses: the invoke policy of a function.
type LambdaPermissionAPI interface {
	GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, opts ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error)
	AddPermission(ctx context.Context, in *lambda.AddPermissionInput, opts ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error)
}

// NewAWSClient builds the adapter with the plain SDK Lambda client.
func NewAWSClient(cfg awssdk.Config, account string) *AWSClient {
	return NewAWSClientWithLambda(cfg, account, awsclient.LambdaSDK(cfg))
}

// NewAWSClientWithLambda is NewAWSClient with the Lambda client of the caller (the one behind the process
// Limiter, for the deploy commands).
func NewAWSClientWithLambda(cfg awssdk.Config, account string, lam LambdaPermissionAPI) *AWSClient {
	return &AWSClient{
		api: awsclient.APIGatewayV2(cfg), lambda: lam, region: cfg.Region, account: account,
		readOpts: []func(*apigatewayv2.Options){func(o *apigatewayv2.Options) { o.Retryer = awsclient.ReadRetryer() }},
	}
}

type mappingAPI interface {
	GetDomainName(context.Context, *apigatewayv2.GetDomainNameInput, ...func(*apigatewayv2.Options)) (*apigatewayv2.GetDomainNameOutput, error)
	GetApiMappings(context.Context, *apigatewayv2.GetApiMappingsInput, ...func(*apigatewayv2.Options)) (*apigatewayv2.GetApiMappingsOutput, error)
}

type apiTagger interface {
	TagResource(context.Context, *apigatewayv2.TagResourceInput, ...func(*apigatewayv2.Options)) (*apigatewayv2.TagResourceOutput, error)
}

func tagAPI(ctx context.Context, client apiTagger, region, apiID string) error {
	_, err := client.TagResource(ctx, &apigatewayv2.TagResourceInput{
		ResourceArn: awssdk.String(fmt.Sprintf("arn:aws:apigateway:%s::/apis/%s", region, apiID)),
		Tags:        map[string]string{"managedBy": config.ManagedBy},
	})
	return err
}

type MappingReadKind string

const (
	MappingNotFound  MappingReadKind = "not_found"
	MappingDenied    MappingReadKind = "access_denied"
	MappingReadError MappingReadKind = "read_error"
)

type MappingReadFailure struct {
	Kind      MappingReadKind
	Operation string
	Resource  string
	Err       error
}

func (e *MappingReadFailure) Error() string {
	return fmt.Sprintf("%s %s %q: %v", e.Kind, e.Operation, e.Resource, e.Err)
}

func (e *MappingReadFailure) Unwrap() error { return e.Err }

func (c *AWSClient) GetDomain(ctx context.Context, domain string) error {
	return getDomain(ctx, c.api, domain, c.readOpts...)
}

func (c *AWSClient) ListAPIMappings(ctx context.Context, domain, token string) (MappingPage, error) {
	return listAPIMappings(ctx, c.api, domain, token, c.readOpts...)
}

func (c *AWSClient) ReadDomainMappings(ctx context.Context, domain string) ([]ObservedMapping, error) {
	return readDomainMappings(ctx, c.api, domain, c.readOpts...)
}

func (c *AWSClient) CreateAPIMapping(ctx context.Context, mapping MappingSpec) (string, error) {
	out, err := c.api.CreateApiMapping(ctx, &apigatewayv2.CreateApiMappingInput{
		DomainName: awssdk.String(mapping.DomainName), ApiMappingKey: awssdk.String(mapping.Key),
		ApiId: awssdk.String(mapping.APIID), Stage: awssdk.String(mapping.Stage),
	})
	if err != nil {
		return "", err
	}
	return awssdk.ToString(out.ApiMappingId), nil
}

func readDomainMappings(ctx context.Context, client mappingAPI, domain string, opts ...func(*apigatewayv2.Options)) ([]ObservedMapping, error) {
	if err := getDomain(ctx, client, domain, opts...); err != nil {
		return nil, err
	}
	var mappings []ObservedMapping
	for token := ""; ; {
		page, err := listAPIMappings(ctx, client, domain, token, opts...)
		if err != nil {
			return nil, err
		}
		mappings = append(mappings, page.Items...)
		if page.Next == "" {
			return mappings, nil
		}
		token = page.Next
	}
}

func getDomain(ctx context.Context, client mappingAPI, domain string, opts ...func(*apigatewayv2.Options)) error {
	_, err := client.GetDomainName(ctx, &apigatewayv2.GetDomainNameInput{DomainName: awssdk.String(domain)}, opts...)
	if err != nil {
		return mappingReadFailure("GetDomainName", domain, err)
	}
	return nil
}

func listAPIMappings(ctx context.Context, client mappingAPI, domain, token string, opts ...func(*apigatewayv2.Options)) (MappingPage, error) {
	out, err := client.GetApiMappings(ctx, &apigatewayv2.GetApiMappingsInput{DomainName: awssdk.String(domain), NextToken: optionalString(token)}, opts...)
	if err != nil {
		return MappingPage{}, mappingReadFailure("GetApiMappings", domain, err)
	}
	page := MappingPage{Next: awssdk.ToString(out.NextToken)}
	for _, item := range out.Items {
		page.Items = append(page.Items, ObservedMapping{
			ID: awssdk.ToString(item.ApiMappingId), DomainName: domain,
			Key: awssdk.ToString(item.ApiMappingKey), APIID: awssdk.ToString(item.ApiId), Stage: awssdk.ToString(item.Stage),
		})
	}
	return page, nil
}

func mappingReadFailure(operation, resource string, err error) error {
	kind := MappingReadError
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case string(awsutil.ErrNotFound), string(awsutil.ErrResourceNotFound):
			kind = MappingNotFound
		case string(awsutil.ErrAccessDenied), string(awsutil.ErrForbidden):
			kind = MappingDenied
		}
	}
	return &MappingReadFailure{Kind: kind, Operation: operation, Resource: resource, Err: err}
}

func (c *AWSClient) ListAPIs(ctx context.Context, token string) (APIPage, error) {
	out, err := c.api.GetApis(ctx, &apigatewayv2.GetApisInput{NextToken: optionalString(token)}, c.readOpts...)
	if err != nil {
		return APIPage{}, err
	}
	page := APIPage{Next: awssdk.ToString(out.NextToken)}
	for _, item := range out.Items {
		page.Items = append(page.Items, API{ID: awssdk.ToString(item.ApiId), Name: awssdk.ToString(item.Name), ManagedBy: item.Tags["managedBy"]})
	}
	return page, nil
}

// GetAPI reads one API by id (read only).
func (c *AWSClient) GetAPI(ctx context.Context, id string) (API, error) {
	out, err := c.api.GetApi(ctx, &apigatewayv2.GetApiInput{ApiId: awssdk.String(id)}, c.readOpts...)
	if err != nil {
		return API{}, err
	}
	return API{ID: awssdk.ToString(out.ApiId), Name: awssdk.ToString(out.Name), ManagedBy: out.Tags["managedBy"]}, nil
}

func (c *AWSClient) CreateAPI(ctx context.Context, name string) (API, error) {
	out, err := c.api.CreateApi(ctx, &apigatewayv2.CreateApiInput{
		Name: awssdk.String(name), ProtocolType: apigatewaytypes.ProtocolTypeHttp,
		Tags: map[string]string{"managedBy": "draft-deploy"},
	})
	if err != nil {
		return API{}, err
	}
	if err := tagAPI(ctx, c.api, c.region, awssdk.ToString(out.ApiId)); err != nil {
		return API{}, fmt.Errorf("tagging API %q: %w", awssdk.ToString(out.ApiId), err)
	}
	return API{ID: awssdk.ToString(out.ApiId), Name: awssdk.ToString(out.Name), ManagedBy: config.ManagedBy}, nil
}

func (c *AWSClient) EnsureAPIStage(ctx context.Context, apiID, stage string) error {
	_, err := c.GetStage(ctx, apiID, stage)
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != string(awsutil.ErrNotFound) {
		return err
	}
	_, err = c.api.CreateStage(ctx, &apigatewayv2.CreateStageInput{ApiId: awssdk.String(apiID), StageName: awssdk.String(stage), AutoDeploy: awssdk.Bool(false)})
	return err
}

func (c *AWSClient) GetStage(ctx context.Context, apiID, stage string) (Observed, error) {
	out, err := c.api.GetStage(ctx, &apigatewayv2.GetStageInput{ApiId: awssdk.String(apiID), StageName: awssdk.String(stage)}, c.readOpts...)
	if err != nil {
		return Observed{}, err
	}
	state := Observed{APIID: apiID, Stage: awssdk.ToString(out.StageName), AutoDeploy: awssdk.ToBool(out.AutoDeploy), ActiveDeployment: awssdk.ToString(out.DeploymentId)}
	if out.DefaultRouteSettings != nil {
		state.Metrics = out.DefaultRouteSettings.DetailedMetricsEnabled
	}
	return state, nil
}

func (c *AWSClient) GetAPISettings(ctx context.Context, apiID string) (map[string]any, error) {
	out, err := c.api.GetApi(ctx, &apigatewayv2.GetApiInput{ApiId: awssdk.String(apiID)}, c.readOpts...)
	if err != nil {
		return nil, err
	}
	if out.CorsConfiguration == nil {
		return nil, nil
	}
	cors := out.CorsConfiguration
	result := map[string]any{}
	if cors.AllowCredentials != nil && awssdk.ToBool(cors.AllowCredentials) {
		result["allowCredentials"] = true
	}
	if len(cors.AllowHeaders) > 0 {
		result["allowHeaders"] = cors.AllowHeaders
	}
	if len(cors.AllowMethods) > 0 {
		result["allowMethods"] = cors.AllowMethods
	}
	if len(cors.AllowOrigins) > 0 {
		result["allowOrigins"] = cors.AllowOrigins
	}
	if len(cors.ExposeHeaders) > 0 {
		result["exposeHeaders"] = cors.ExposeHeaders
	}
	if cors.MaxAge != nil && awssdk.ToInt32(cors.MaxAge) != 0 {
		result["maxAge"] = int(awssdk.ToInt32(cors.MaxAge))
	}
	return result, nil
}

func (c *AWSClient) ListRoutes(ctx context.Context, apiID, token string) (RoutePage, error) {
	out, err := c.api.GetRoutes(ctx, &apigatewayv2.GetRoutesInput{ApiId: awssdk.String(apiID), NextToken: optionalString(token)}, c.readOpts...)
	if err != nil {
		return RoutePage{}, err
	}
	page := RoutePage{Next: awssdk.ToString(out.NextToken)}
	for _, item := range out.Items {
		page.Items = append(page.Items, ObservedRoute{ID: awssdk.ToString(item.RouteId), RouteKey: awssdk.ToString(item.RouteKey), Target: awssdk.ToString(item.Target), AuthorizationType: string(item.AuthorizationType), AuthorizerID: awssdk.ToString(item.AuthorizerId)})
	}
	return page, nil
}

// ListAuthorizers reads one page of the API's authorizers (apigateway:GET on
// /apis/{id}/authorizers).
func (c *AWSClient) ListAuthorizers(ctx context.Context, apiID, token string) (AuthorizerPage, error) {
	out, err := c.api.GetAuthorizers(ctx, &apigatewayv2.GetAuthorizersInput{ApiId: awssdk.String(apiID), NextToken: optionalString(token)}, c.readOpts...)
	if err != nil {
		return AuthorizerPage{}, err
	}
	page := AuthorizerPage{Next: awssdk.ToString(out.NextToken)}
	for _, item := range out.Items {
		page.Items = append(page.Items, ObservedAuthorizer{ID: awssdk.ToString(item.AuthorizerId), Name: awssdk.ToString(item.Name), Type: string(item.AuthorizerType)})
	}
	return page, nil
}

func (c *AWSClient) GetIntegration(ctx context.Context, apiID, integrationID string) (ObservedIntegration, error) {
	out, err := c.api.GetIntegration(ctx, &apigatewayv2.GetIntegrationInput{ApiId: awssdk.String(apiID), IntegrationId: awssdk.String(integrationID)}, c.readOpts...)
	if err != nil {
		return ObservedIntegration{}, err
	}
	uri := awssdk.ToString(out.IntegrationUri)
	return ObservedIntegration{ID: awssdk.ToString(out.IntegrationId), Type: string(out.IntegrationType), IntegrationURI: uri, FunctionARN: functionARNFromURI(uri)}, nil
}

// UpdateStageAutoDeploy sets AutoDeploy of a stage. A non-empty deploymentID is sent in the same call:
// turning AutoDeploy off on a stage that serves a deployment pins that deployment, the way PromoteStage does.
func (c *AWSClient) UpdateStageAutoDeploy(ctx context.Context, apiID, stage string, enabled bool, deploymentID string) error {
	in := &apigatewayv2.UpdateStageInput{ApiId: awssdk.String(apiID), StageName: awssdk.String(stage), AutoDeploy: awssdk.Bool(enabled)}
	if deploymentID != "" {
		in.DeploymentId = awssdk.String(deploymentID)
	}
	_, err := c.api.UpdateStage(ctx, in)
	return err
}

func (c *AWSClient) ReimportAPI(ctx context.Context, apiID string, body []byte) ([]string, error) {
	out, err := c.api.ReimportApi(ctx, &apigatewayv2.ReimportApiInput{ApiId: awssdk.String(apiID), Body: awssdk.String(string(body)), FailOnWarnings: awssdk.Bool(false)})
	if err != nil {
		return nil, err
	}
	return out.Warnings, nil
}

func (c *AWSClient) CreateDeployment(ctx context.Context, apiID, description string) (string, error) {
	out, err := c.api.CreateDeployment(ctx, &apigatewayv2.CreateDeploymentInput{ApiId: awssdk.String(apiID), Description: awssdk.String(description)})
	if err != nil {
		return "", err
	}
	return awssdk.ToString(out.DeploymentId), nil
}

func (c *AWSClient) PromoteStage(ctx context.Context, apiID, stage, deploymentID string) error {
	_, err := c.api.UpdateStage(ctx, &apigatewayv2.UpdateStageInput{ApiId: awssdk.String(apiID), StageName: awssdk.String(stage), DeploymentId: awssdk.String(deploymentID), AutoDeploy: awssdk.Bool(false)})
	return err
}

func (c *AWSClient) WaitDeploymentReady(ctx context.Context, apiID, deploymentID string) error {
	deadline := time.NewTimer(deploymentPollLimit)
	defer deadline.Stop()
	ticker := time.NewTicker(deploymentPollEvery)
	defer ticker.Stop()
	for {
		out, err := c.api.GetDeployment(ctx, &apigatewayv2.GetDeploymentInput{ApiId: awssdk.String(apiID), DeploymentId: awssdk.String(deploymentID)}, c.readOpts...)
		if err != nil {
			return err
		}
		switch out.DeploymentStatus {
		case apigatewaytypes.DeploymentStatusDeployed:
			return nil
		case apigatewaytypes.DeploymentStatusFailed:
			return fmt.Errorf("deployment failed: %s", awssdk.ToString(out.DeploymentStatusMessage))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("deployment did not become ready within %s", deploymentPollLimit)
		case <-ticker.C:
		}
	}
}

func (c *AWSClient) GetAliasPolicy(ctx context.Context, functionName, alias string) ([]byte, error) {
	out, err := c.lambda.GetPolicy(ctx, &lambda.GetPolicyInput{FunctionName: awssdk.String(functionName), Qualifier: awssdk.String(alias)})
	if err != nil {
		var missing *lambdatypes.ResourceNotFoundException
		if errors.As(err, &missing) {
			return []byte(`{"Statement":[]}`), nil
		}
		return nil, err
	}
	return []byte(awssdk.ToString(out.Policy)), nil
}

func (c *AWSClient) AddAPIGatewayPermission(ctx context.Context, functionName, alias, apiID, statementID string) error {
	sourceArn := "arn:aws:execute-api:" + c.region + ":" + c.account + ":" + apiID + "/*/*"
	_, err := c.lambda.AddPermission(ctx, &lambda.AddPermissionInput{FunctionName: awssdk.String(functionName), Qualifier: awssdk.String(alias), Action: awssdk.String("lambda:InvokeFunction"), Principal: awssdk.String(apiGatewayPrincipal), StatementId: awssdk.String(statementID), SourceArn: awssdk.String(sourceArn)})
	return err
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return awssdk.String(value)
}

func functionARNFromURI(uri string) string {
	const marker = "/functions/"
	start := strings.Index(uri, marker)
	if start < 0 {
		return ""
	}
	value := strings.TrimSuffix(uri[start+len(marker):], "/invocations")
	if decoded, err := url.PathUnescape(value); err == nil {
		return decoded
	}
	return value
}
