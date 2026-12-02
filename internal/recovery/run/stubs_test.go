package run

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

// Clients that planning never calls: they only have to exist for the Kit. The
// embedded nil interfaces panic if a test reaches a method it did not define,
// which is what we want: planning must not call them.
type (
	stubMetrics struct{}
	stubAliases struct{}
	stubLister  struct{}
	stubTrig    struct{ triggers.LambdaAPI }
	stubEB      struct{ triggers.EventBridgeAPI }
	stubPerm    struct{ triggers.PermissionAPI }
	stubAPI     struct{ apiv2.APIGatewayV2 }
	stubAPIPerm struct{ apiv2.LambdaPermissions }
	stubIAM     struct{ resources.IAM }
)

func (stubMetrics) GetMetricStatistics(context.Context, *cloudwatch.GetMetricStatisticsInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	return &cloudwatch.GetMetricStatisticsOutput{}, nil
}

func (stubAliases) ListAliases(context.Context, *lambda.ListAliasesInput, ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	return &lambda.ListAliasesOutput{}, nil
}

func (stubLister) ListEventSourceMappings(context.Context, *lambda.ListEventSourceMappingsInput, ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return &lambda.ListEventSourceMappingsOutput{}, nil
}

// allClients gives every client the plans of the tests can need.
func (e *env) allClients() Clients {
	c := e.baseClients()
	if e.logs != nil {
		c.Logs = e.logs
	}
	return c
}

func (e *env) baseClients() Clients {
	return Clients{
		Lambda: e.lam, Invoker: e.lam, Metrics: stubMetrics{}, Aliases: stubAliases{}, Lifecycle: stubLister{},
		Triggers: stubTrig{}, EventBridge: stubEB{}, Permissions: stubPerm{}, API: stubAPI{}, APIPerms: stubAPIPerm{}, IAM: stubIAM{},
	}
}

// The verifier of a refused step reads AWS: answer "nothing there".
func (stubTrig) GetPolicy(context.Context, *lambda.GetPolicyInput, ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	return nil, &lambdatypes.ResourceNotFoundException{}
}

func (stubTrig) ListEventSourceMappings(context.Context, *lambda.ListEventSourceMappingsInput, ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return &lambda.ListEventSourceMappingsOutput{}, nil
}

func (stubEB) DescribeRule(context.Context, *eventbridge.DescribeRuleInput, ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error) {
	return nil, &ebtypes.ResourceNotFoundException{}
}

func (stubEB) ListTargetsByRule(context.Context, *eventbridge.ListTargetsByRuleInput, ...func(*eventbridge.Options)) (*eventbridge.ListTargetsByRuleOutput, error) {
	return &eventbridge.ListTargetsByRuleOutput{}, nil
}
