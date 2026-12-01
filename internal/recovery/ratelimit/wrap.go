package ratelimit

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// TriggerAPI is the Lambda surface of the trigger steps (steps/triggers.LambdaAPI).
type TriggerAPI interface {
	ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, opts ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error)
	CreateEventSourceMapping(ctx context.Context, in *lambda.CreateEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error)
	UpdateEventSourceMapping(ctx context.Context, in *lambda.UpdateEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error)
	DeleteEventSourceMapping(ctx context.Context, in *lambda.DeleteEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.DeleteEventSourceMappingOutput, error)
	GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, opts ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error)
}

// Full is every Lambda interface of the recoverable mode; *lambda.Client satisfies it.
type Full interface {
	awsapi.Lambda
	awsapi.LambdaAliasLister
	awsapi.LambdaPermissions
	TriggerAPI
}

// Client is a Full whose every call goes through a Limiter. It also satisfies
// awsapi.LambdaReader, awsapi.LambdaWriter, awsapi.LambdaTriggerLister,
// steps/triggers.LambdaAPI and steps/triggers.PermissionAPI, so it can be handed
// to every field of run.Clients. Invoke is data plane and is not wrapped: the
// healthcheck client keeps its own.
type Client struct {
	awsapi.Lambda
	awsapi.LambdaAliasLister
	awsapi.LambdaPermissions
	TriggerAPI
}

// Wrap puts l in front of every call of inner.
func Wrap(l *Limiter, inner Full) *Client {
	return &Client{WrapLambda(l, inner), WrapAliasLister(l, inner), WrapPermissions(l, inner), WrapTriggers(l, inner)}
}

// do is the whole decorator: wait for a slot, call, tell the limiter the answer.
// The error is returned untouched: the limiter paces, it does not retry.
func do[T any](ctx context.Context, l *Limiter, op string, f func() (*T, error)) (*T, error) {
	sent, err := l.Acquire(ctx, op)
	if err != nil {
		return nil, err
	}
	out, err := f()
	l.Report(op, sent, err)
	return out, err
}

// WrapLambda limits the calls of an awsapi.Lambda.
func WrapLambda(l *Limiter, inner awsapi.Lambda) awsapi.Lambda { return &lambdaClient{l: l, in: inner} }

type lambdaClient struct {
	l  *Limiter
	in awsapi.Lambda
}

func (c *lambdaClient) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return do(ctx, c.l, "GetFunction", func() (*lambda.GetFunctionOutput, error) { return c.in.GetFunction(ctx, in, o...) })
}

func (c *lambdaClient) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return do(ctx, c.l, "GetAlias", func() (*lambda.GetAliasOutput, error) { return c.in.GetAlias(ctx, in, o...) })
}

func (c *lambdaClient) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	return do(ctx, c.l, "ListVersionsByFunction", func() (*lambda.ListVersionsByFunctionOutput, error) {
		return c.in.ListVersionsByFunction(ctx, in, o...)
	})
}

func (c *lambdaClient) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	return do(ctx, c.l, "GetFunctionConcurrency", func() (*lambda.GetFunctionConcurrencyOutput, error) {
		return c.in.GetFunctionConcurrency(ctx, in, o...)
	})
}

func (c *lambdaClient) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	return do(ctx, c.l, "GetProvisionedConcurrencyConfig", func() (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
		return c.in.GetProvisionedConcurrencyConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	return do(ctx, c.l, "GetFunctionEventInvokeConfig", func() (*lambda.GetFunctionEventInvokeConfigOutput, error) {
		return c.in.GetFunctionEventInvokeConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) ListTags(ctx context.Context, in *lambda.ListTagsInput, o ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	return do(ctx, c.l, "ListTags", func() (*lambda.ListTagsOutput, error) { return c.in.ListTags(ctx, in, o...) })
}

func (c *lambdaClient) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, o ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	return do(ctx, c.l, "CreateFunction", func() (*lambda.CreateFunctionOutput, error) { return c.in.CreateFunction(ctx, in, o...) })
}

func (c *lambdaClient) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	return do(ctx, c.l, "DeleteFunction", func() (*lambda.DeleteFunctionOutput, error) { return c.in.DeleteFunction(ctx, in, o...) })
}

func (c *lambdaClient) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	return do(ctx, c.l, "UpdateFunctionCode", func() (*lambda.UpdateFunctionCodeOutput, error) { return c.in.UpdateFunctionCode(ctx, in, o...) })
}

func (c *lambdaClient) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	return do(ctx, c.l, "UpdateFunctionConfiguration", func() (*lambda.UpdateFunctionConfigurationOutput, error) {
		return c.in.UpdateFunctionConfiguration(ctx, in, o...)
	})
}

func (c *lambdaClient) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	return do(ctx, c.l, "PublishVersion", func() (*lambda.PublishVersionOutput, error) { return c.in.PublishVersion(ctx, in, o...) })
}

func (c *lambdaClient) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, o ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	return do(ctx, c.l, "CreateAlias", func() (*lambda.CreateAliasOutput, error) { return c.in.CreateAlias(ctx, in, o...) })
}

func (c *lambdaClient) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	return do(ctx, c.l, "UpdateAlias", func() (*lambda.UpdateAliasOutput, error) { return c.in.UpdateAlias(ctx, in, o...) })
}

func (c *lambdaClient) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	return do(ctx, c.l, "PutFunctionConcurrency", func() (*lambda.PutFunctionConcurrencyOutput, error) {
		return c.in.PutFunctionConcurrency(ctx, in, o...)
	})
}

func (c *lambdaClient) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	return do(ctx, c.l, "DeleteFunctionConcurrency", func() (*lambda.DeleteFunctionConcurrencyOutput, error) {
		return c.in.DeleteFunctionConcurrency(ctx, in, o...)
	})
}

func (c *lambdaClient) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	return do(ctx, c.l, "PutProvisionedConcurrencyConfig", func() (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
		return c.in.PutProvisionedConcurrencyConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	return do(ctx, c.l, "DeleteProvisionedConcurrencyConfig", func() (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
		return c.in.DeleteProvisionedConcurrencyConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	return do(ctx, c.l, "PutFunctionEventInvokeConfig", func() (*lambda.PutFunctionEventInvokeConfigOutput, error) {
		return c.in.PutFunctionEventInvokeConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	return do(ctx, c.l, "DeleteFunctionEventInvokeConfig", func() (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
		return c.in.DeleteFunctionEventInvokeConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) TagResource(ctx context.Context, in *lambda.TagResourceInput, o ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	return do(ctx, c.l, "TagResource", func() (*lambda.TagResourceOutput, error) { return c.in.TagResource(ctx, in, o...) })
}

func (c *lambdaClient) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, o ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	return do(ctx, c.l, "UntagResource", func() (*lambda.UntagResourceOutput, error) { return c.in.UntagResource(ctx, in, o...) })
}

// WrapAliasLister limits ListAliases.
func WrapAliasLister(l *Limiter, inner awsapi.LambdaAliasLister) awsapi.LambdaAliasLister {
	return &aliasLister{l: l, in: inner}
}

type aliasLister struct {
	l  *Limiter
	in awsapi.LambdaAliasLister
}

func (c *aliasLister) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, o ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	return do(ctx, c.l, "ListAliases", func() (*lambda.ListAliasesOutput, error) { return c.in.ListAliases(ctx, in, o...) })
}

// WrapPermissions limits AddPermission and RemovePermission (control plane).
func WrapPermissions(l *Limiter, inner awsapi.LambdaPermissions) awsapi.LambdaPermissions {
	return &permissions{l: l, in: inner}
}

type permissions struct {
	l  *Limiter
	in awsapi.LambdaPermissions
}

func (c *permissions) AddPermission(ctx context.Context, in *lambda.AddPermissionInput, o ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	return do(ctx, c.l, "AddPermission", func() (*lambda.AddPermissionOutput, error) { return c.in.AddPermission(ctx, in, o...) })
}

func (c *permissions) RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput, o ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	return do(ctx, c.l, "RemovePermission", func() (*lambda.RemovePermissionOutput, error) { return c.in.RemovePermission(ctx, in, o...) })
}

// WrapTriggers limits the event source mapping calls (control plane) and GetPolicy
// (its own class).
func WrapTriggers(l *Limiter, inner TriggerAPI) TriggerAPI { return &triggers{l: l, in: inner} }

type triggers struct {
	l  *Limiter
	in TriggerAPI
}

func (c *triggers) ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, o ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return do(ctx, c.l, "ListEventSourceMappings", func() (*lambda.ListEventSourceMappingsOutput, error) {
		return c.in.ListEventSourceMappings(ctx, in, o...)
	})
}

func (c *triggers) CreateEventSourceMapping(ctx context.Context, in *lambda.CreateEventSourceMappingInput, o ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error) {
	return do(ctx, c.l, "CreateEventSourceMapping", func() (*lambda.CreateEventSourceMappingOutput, error) {
		return c.in.CreateEventSourceMapping(ctx, in, o...)
	})
}

func (c *triggers) UpdateEventSourceMapping(ctx context.Context, in *lambda.UpdateEventSourceMappingInput, o ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error) {
	return do(ctx, c.l, "UpdateEventSourceMapping", func() (*lambda.UpdateEventSourceMappingOutput, error) {
		return c.in.UpdateEventSourceMapping(ctx, in, o...)
	})
}

func (c *triggers) DeleteEventSourceMapping(ctx context.Context, in *lambda.DeleteEventSourceMappingInput, o ...func(*lambda.Options)) (*lambda.DeleteEventSourceMappingOutput, error) {
	return do(ctx, c.l, "DeleteEventSourceMapping", func() (*lambda.DeleteEventSourceMappingOutput, error) {
		return c.in.DeleteEventSourceMapping(ctx, in, o...)
	})
}

func (c *triggers) GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, o ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	return do(ctx, c.l, "GetPolicy", func() (*lambda.GetPolicyOutput, error) { return c.in.GetPolicy(ctx, in, o...) })
}
