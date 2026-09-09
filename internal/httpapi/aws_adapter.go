package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	apigatewaytypes "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

const (
	deploymentPollEvery = time.Second
	deploymentPollLimit = 2 * time.Minute
)

// AWSClient adapts the AWS SDK clients to the SDK-independent controller
// contract. The controller remains testable without credentials or AWS calls.
type AWSClient struct {
	api     *apigatewayv2.Client
	lambda  *lambda.Client
	region  string
	account string
}

func NewAWSClient(cfg awssdk.Config, account string) *AWSClient {
	return &AWSClient{api: apigatewayv2.NewFromConfig(cfg), lambda: lambda.NewFromConfig(cfg), region: cfg.Region, account: account}
}

func (c *AWSClient) ListAPIs(ctx context.Context, token string) (APIPage, error) {
	out, err := c.api.GetApis(ctx, &apigatewayv2.GetApisInput{NextToken: optionalString(token)})
	if err != nil {
		return APIPage{}, err
	}
	page := APIPage{Next: awssdk.ToString(out.NextToken)}
	for _, item := range out.Items {
		page.Items = append(page.Items, API{ID: awssdk.ToString(item.ApiId), Name: awssdk.ToString(item.Name)})
	}
	return page, nil
}

func (c *AWSClient) GetStage(ctx context.Context, apiID, stage string) (Observed, error) {
	out, err := c.api.GetStage(ctx, &apigatewayv2.GetStageInput{ApiId: awssdk.String(apiID), StageName: awssdk.String(stage)})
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
	out, err := c.api.GetApi(ctx, &apigatewayv2.GetApiInput{ApiId: awssdk.String(apiID)})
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
	out, err := c.api.GetRoutes(ctx, &apigatewayv2.GetRoutesInput{ApiId: awssdk.String(apiID), NextToken: optionalString(token)})
	if err != nil {
		return RoutePage{}, err
	}
	page := RoutePage{Next: awssdk.ToString(out.NextToken)}
	for _, item := range out.Items {
		page.Items = append(page.Items, ObservedRoute{ID: awssdk.ToString(item.RouteId), RouteKey: awssdk.ToString(item.RouteKey), Target: awssdk.ToString(item.Target)})
	}
	return page, nil
}

func (c *AWSClient) GetIntegration(ctx context.Context, apiID, integrationID string) (ObservedIntegration, error) {
	out, err := c.api.GetIntegration(ctx, &apigatewayv2.GetIntegrationInput{ApiId: awssdk.String(apiID), IntegrationId: awssdk.String(integrationID)})
	if err != nil {
		return ObservedIntegration{}, err
	}
	uri := awssdk.ToString(out.IntegrationUri)
	return ObservedIntegration{ID: awssdk.ToString(out.IntegrationId), Type: string(out.IntegrationType), IntegrationURI: uri, FunctionARN: functionARNFromURI(uri)}, nil
}

func (c *AWSClient) UpdateStageAutoDeploy(ctx context.Context, apiID, stage string, enabled bool) error {
	_, err := c.api.UpdateStage(ctx, &apigatewayv2.UpdateStageInput{ApiId: awssdk.String(apiID), StageName: awssdk.String(stage), AutoDeploy: awssdk.Bool(enabled)})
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
		out, err := c.api.GetDeployment(ctx, &apigatewayv2.GetDeploymentInput{ApiId: awssdk.String(apiID), DeploymentId: awssdk.String(deploymentID)})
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
