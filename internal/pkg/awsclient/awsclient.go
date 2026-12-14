// Package awsclient is the ONLY place that builds AWS service clients. Nothing else may call
// lambda.NewFromConfig (or the constructor of any other service): TestNoBareClientConstructors fails
// the build of anyone who does.
//
// Lambda is the service with the 15 req/s control plane quota that every deploy of an account shares,
// so its client is never the bare SDK one: it is a ratelimit.Client, every call (read or write) goes
// through the process Limiter, a throttled read is sent again (12 attempts, Retry-After honoured, each
// attempt paced), the SDK's own retryer is off (it would retry where the Limiter cannot see) and the
// writes keep the semantics of their caller (the engine's INTENT/Verify in the recoverable mode; a
// throttle-only retry in the classic deployer, which has no engine).
//
// Every other service keeps the SDK retryer, with a sane default (Tune): 10 attempts, backoff capped
// at 20 s, no client side token bucket, so a throttle is waited out instead of failing after three
// quick attempts.
package awsclient

import (
	"context"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	awsratelimit "github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// Retry defaults of every service but Lambda.
const (
	DefaultMaxAttempts = 10
	DefaultMaxBackoff  = 20 * time.Second
)

// Tune gives cfg the retry settings of the non-Lambda services unless the caller already chose its
// own (a Retryer, or an explicit RetryMaxAttempts): standard mode, DefaultMaxAttempts, exponential
// backoff with jitter capped at DefaultMaxBackoff, no client side retry quota.
func Tune(cfg awssdk.Config) awssdk.Config {
	if cfg.Retryer != nil || cfg.RetryMaxAttempts != 0 {
		return cfg
	}
	cfg.RetryMode = awssdk.RetryModeStandard
	cfg.Retryer = ReadRetryer
	return cfg
}

// ReadRetryer is the retryer Tune installs; a client built without retries uses it per call for the
// reads that repeat safely.
func ReadRetryer() awssdk.Retryer {
	return retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = DefaultMaxAttempts
		o.MaxBackoff = DefaultMaxBackoff
		o.RateLimiter = awsratelimit.None
	})
}

// LambdaAPI is the whole Lambda surface the deploy commands use: *lambda.Client and the limited client of
// internal/recovery/lambdaclient both satisfy it.
type LambdaAPI interface {
	GetFunction(ctx context.Context, in *lambda.GetFunctionInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error)
	GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error)
	ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, opts ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error)
	GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error)
	GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error)
	GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error)
	ListTags(ctx context.Context, in *lambda.ListTagsInput, opts ...func(*lambda.Options)) (*lambda.ListTagsOutput, error)
	CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, opts ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error)
	DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error)
	UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, opts ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error)
	UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, opts ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error)
	PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, opts ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error)
	CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, opts ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error)
	UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, opts ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error)
	PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error)
	DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error)
	PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error)
	DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error)
	PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error)
	DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error)
	TagResource(ctx context.Context, in *lambda.TagResourceInput, opts ...func(*lambda.Options)) (*lambda.TagResourceOutput, error)
	UntagResource(ctx context.Context, in *lambda.UntagResourceInput, opts ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error)
	ListAliases(ctx context.Context, in *lambda.ListAliasesInput, opts ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error)
	AddPermission(ctx context.Context, in *lambda.AddPermissionInput, opts ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error)
	RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput, opts ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error)
	ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, opts ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error)
	CreateEventSourceMapping(ctx context.Context, in *lambda.CreateEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error)
	UpdateEventSourceMapping(ctx context.Context, in *lambda.UpdateEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error)
	DeleteEventSourceMapping(ctx context.Context, in *lambda.DeleteEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.DeleteEventSourceMappingOutput, error)
	GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, opts ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error)
	Invoke(ctx context.Context, in *lambda.InvokeInput, opts ...func(*lambda.Options)) (*lambda.InvokeOutput, error)
}

var _ LambdaAPI = (*lambda.Client)(nil)

// LambdaSDK builds the plain SDK Lambda client with the tuned retryer. It is what the classic deployer
// gets when nothing injects a limited client (internal/recovery/lambdaclient builds those), and what the
// limited ones are made of.
func LambdaSDK(cfg awssdk.Config) *lambda.Client { return lambda.NewFromConfig(Tune(cfg)) }

// LambdaSDKDefault builds the Lambda client with the SDK's own default retryer (3 attempts), ignoring the one Tune
// installed. It is what the classic deployer used before the factory existed, and the classic healthcheck Invoke
// keeps it: an Invoke may have run the function, so it must not be repeated up to 10 times on a 5xx or a timeout.
func LambdaSDKDefault(cfg awssdk.Config) *lambda.Client {
	cfg.Retryer = nil
	return lambda.NewFromConfig(cfg)
}

// LambdaSingleAttempt builds a Lambda client with the SDK retryer OFF (RetryMaxAttempts=1): an SDK retry
// happens inside the call, where the Limiter neither paces nor sees it, and a retry of a mutation belongs to
// the engine. The reads are retried by the decorator that wraps it.
func LambdaSingleAttempt(cfg awssdk.Config) *lambda.Client {
	cfg.RetryMaxAttempts = 1
	cfg.Retryer = func() awssdk.Retryer { return awssdk.NopRetryer{} }
	return lambda.NewFromConfig(cfg)
}

// DynamoDB builds the DynamoDB client.
func DynamoDB(cfg awssdk.Config) *dynamodb.Client { return dynamodb.NewFromConfig(Tune(cfg)) }

// S3 builds the S3 client.
func S3(cfg awssdk.Config) *s3.Client { return s3.NewFromConfig(Tune(cfg)) }

// STS builds the STS client.
func STS(cfg awssdk.Config) *sts.Client { return sts.NewFromConfig(Tune(cfg)) }

// SSM builds the SSM client.
func SSM(cfg awssdk.Config) *ssm.Client { return ssm.NewFromConfig(Tune(cfg)) }

// SecretsManager builds the Secrets Manager client.
func SecretsManager(cfg awssdk.Config) *secretsmanager.Client {
	return secretsmanager.NewFromConfig(Tune(cfg))
}

// IAM builds the IAM client.
func IAM(cfg awssdk.Config) *iam.Client { return iam.NewFromConfig(Tune(cfg)) }

// IAMSingleAttempt builds an IAM client with the SDK retryer off, for the ENSURE_IAM step of the
// recoverable mode: the engine owns the retries of what mutates (an SDK retry inside would apply a
// change behind its back).
func IAMSingleAttempt(cfg awssdk.Config) *iam.Client {
	cfg.RetryMaxAttempts = 1
	cfg.Retryer = func() awssdk.Retryer { return awssdk.NopRetryer{} }
	return iam.NewFromConfig(cfg)
}

// EventBridge builds the EventBridge client.
func EventBridge(cfg awssdk.Config) *eventbridge.Client { return eventbridge.NewFromConfig(Tune(cfg)) }

// CloudWatch builds the CloudWatch client.
func CloudWatch(cfg awssdk.Config) *cloudwatch.Client { return cloudwatch.NewFromConfig(Tune(cfg)) }

// Logs builds the CloudWatch Logs client.
func Logs(cfg awssdk.Config) *cloudwatchlogs.Client { return cloudwatchlogs.NewFromConfig(Tune(cfg)) }

// CloudFormation builds the CloudFormation client.
func CloudFormation(cfg awssdk.Config) *cloudformation.Client {
	return cloudformation.NewFromConfig(Tune(cfg))
}

// APIGatewayV2 builds the API Gateway v2 client.
func APIGatewayV2(cfg awssdk.Config) *apigatewayv2.Client {
	return apigatewayv2.NewFromConfig(Tune(cfg))
}
