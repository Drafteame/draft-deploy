package ratelimit

import (
	"context"
	"time"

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
	awsapi.LambdaInvoker
	TriggerAPI
}

// Client is a Full whose every call goes through a Limiter. It also satisfies
// awsapi.LambdaReader, awsapi.LambdaWriter, awsapi.LambdaTriggerLister,
// steps/triggers.LambdaAPI and steps/triggers.PermissionAPI, so it can be handed
// to every field of run.Clients. Invoke is data plane (ClassUnlimited): it is not
// paced and not retried here, the healthcheck owns its bounded loop.
type Client struct {
	awsapi.Lambda
	awsapi.LambdaAliasLister
	awsapi.LambdaPermissions
	awsapi.LambdaInvoker
	TriggerAPI
}

// Option tunes Wrap.
type Option func(*wrapper)

// WithReadPolicy sets how a throttled READ is sent again (default: ReadPolicy{}, 12 attempts).
func WithReadPolicy(p ReadPolicy) Option {
	return func(w *wrapper) { w.read = &p }
}

// WithWriteRetry makes a throttled WRITE be sent again with policy p. Only for callers that have no
// engine above them (the classic deployer): a throttle is AWS refusing the call before it runs, so
// the repeat is not a duplicate. The recoverable mode does not use it: the engine owns its writes.
func WithWriteRetry(p ReadPolicy) Option {
	return func(w *wrapper) { w.write = &p }
}

// RolePropagationPolicy is the default for a function call that AWS refuses because the role it names has
// not propagated yet: 6 attempts, waits between 1 s and 8 s that add up to about 30 s at most.
var RolePropagationPolicy = ReadPolicy{Attempts: 6, Base: 2 * time.Second, Max: 8 * time.Second}

// WithRolePropagationRetry sets how CreateFunction and UpdateFunctionConfiguration are sent again when
// the role cannot be assumed yet (default: RolePropagationPolicy). Unlike WithWriteRetry it applies to every
// caller, the engine's included: AWS refused the call before running it, so the repeat is not a duplicate.
func WithRolePropagationRetry(p ReadPolicy) Option {
	return func(w *wrapper) { w.role = &p }
}

// Wrap puts l in front of every call of inner. Every READ that AWS throttles is sent again (12
// attempts, equal jitter, Retry-After honoured, each attempt through the Limiter); a write gets one
// attempt unless WithWriteRetry: the engine, not the transport, decides about a mutation.
func Wrap(l *Limiter, inner Full, opts ...Option) *Client {
	w := newWrapper(l, opts)
	return &Client{
		&lambdaClient{w: w, in: inner}, &aliasLister{w: w, in: inner}, &permissions{w: w, in: inner},
		&invoker{w: w, in: inner}, &triggers{w: w, in: inner},
	}
}

// wrapper is what every decorator shares: the Limiter and the retry policies. A nil policy means a
// single attempt.
type wrapper struct {
	l                 *Limiter
	read, write, role *ReadPolicy
}

func newWrapper(l *Limiter, opts []Option) *wrapper {
	w := &wrapper{l: l}
	rp, rolePolicy := ReadPolicy{}, RolePropagationPolicy
	w.read, w.role = &rp, &rolePolicy
	for _, o := range opts {
		o(w)
	}
	for _, p := range []*ReadPolicy{w.read, w.write, w.role} {
		if p != nil && p.Clock == nil {
			p.Clock = RealClock{}
		}
	}
	return w
}

// readOps are the Lambda operations that only read.
var readOps = map[string]bool{
	"GetFunction": true, "GetAlias": true, "ListVersionsByFunction": true, "GetFunctionConcurrency": true,
	"GetProvisionedConcurrencyConfig": true, "GetFunctionEventInvokeConfig": true, "ListTags": true,
	"ListAliases": true, "ListEventSourceMappings": true, "GetPolicy": true,
}

// rolePropagationOps are the calls that name the role of a function: the ones that fail while IAM
// has not propagated it.
var rolePropagationOps = map[string]bool{"CreateFunction": true, "UpdateFunctionConfiguration": true}

func (w *wrapper) policy(op string) *ReadPolicy {
	switch {
	case ClassOf(op) == ClassUnlimited:
		return nil
	case readOps[op]:
		return w.read
	}
	return w.write
}

// do is the whole decorator: wait for a slot, call, tell the limiter the answer and, for a throttle
// the policy of op sends again, wait and repeat (each attempt paced and learned from).
func do[T any](ctx context.Context, w *wrapper, op string, f func() (*T, error)) (*T, error) {
	pol := w.policy(op)
	ctx = WithBudget(ctx, DefaultWaitCap)
	cnt := w.l.ops.of(op)
	for attempt := 1; ; attempt++ {
		sent, err := w.l.Acquire(ctx, op)
		if err != nil {
			return nil, err
		}
		out, err := f()
		cnt.calls.Add(1)
		throttled := err != nil && IsThrottle(err)
		if throttled {
			cnt.throttled.Add(1)
		}
		w.l.Report(op, sent, err)
		retry := pol
		if !throttled && rolePropagationOps[op] && IsRolePropagation(err) {
			retry = w.role
		} else if !throttled {
			retry = nil
		}
		if retry == nil || attempt >= retry.attempts() {
			return out, err
		}
		d := retry.delay(attempt, err)
		if !BudgetFrom(ctx).Take(d) {
			return out, err // the waiting budget of the whole call chain is spent: the retries ran out
		}
		if serr := retry.Clock.Sleep(ctx, d); serr != nil {
			return nil, serr
		}
		cnt.retries.Add(1)
		cnt.waitedNs.Add(int64(d))
	}
}

// WrapLambda limits the calls of an awsapi.Lambda.
func WrapLambda(l *Limiter, inner awsapi.Lambda) awsapi.Lambda {
	return &lambdaClient{w: &wrapper{l: l}, in: inner}
}

type lambdaClient struct {
	w  *wrapper
	in awsapi.Lambda
}

func (c *lambdaClient) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return do(ctx, c.w, "GetFunction", func() (*lambda.GetFunctionOutput, error) { return c.in.GetFunction(ctx, in, o...) })
}

func (c *lambdaClient) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return do(ctx, c.w, "GetAlias", func() (*lambda.GetAliasOutput, error) { return c.in.GetAlias(ctx, in, o...) })
}

func (c *lambdaClient) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	return do(ctx, c.w, "ListVersionsByFunction", func() (*lambda.ListVersionsByFunctionOutput, error) {
		return c.in.ListVersionsByFunction(ctx, in, o...)
	})
}

func (c *lambdaClient) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	return do(ctx, c.w, "GetFunctionConcurrency", func() (*lambda.GetFunctionConcurrencyOutput, error) {
		return c.in.GetFunctionConcurrency(ctx, in, o...)
	})
}

func (c *lambdaClient) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	return do(ctx, c.w, "GetProvisionedConcurrencyConfig", func() (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
		return c.in.GetProvisionedConcurrencyConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	return do(ctx, c.w, "GetFunctionEventInvokeConfig", func() (*lambda.GetFunctionEventInvokeConfigOutput, error) {
		return c.in.GetFunctionEventInvokeConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) ListTags(ctx context.Context, in *lambda.ListTagsInput, o ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	return do(ctx, c.w, "ListTags", func() (*lambda.ListTagsOutput, error) { return c.in.ListTags(ctx, in, o...) })
}

func (c *lambdaClient) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, o ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	return do(ctx, c.w, "CreateFunction", func() (*lambda.CreateFunctionOutput, error) { return c.in.CreateFunction(ctx, in, o...) })
}

func (c *lambdaClient) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	return do(ctx, c.w, "DeleteFunction", func() (*lambda.DeleteFunctionOutput, error) { return c.in.DeleteFunction(ctx, in, o...) })
}

func (c *lambdaClient) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	return do(ctx, c.w, "UpdateFunctionCode", func() (*lambda.UpdateFunctionCodeOutput, error) { return c.in.UpdateFunctionCode(ctx, in, o...) })
}

func (c *lambdaClient) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	return do(ctx, c.w, "UpdateFunctionConfiguration", func() (*lambda.UpdateFunctionConfigurationOutput, error) {
		return c.in.UpdateFunctionConfiguration(ctx, in, o...)
	})
}

func (c *lambdaClient) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	return do(ctx, c.w, "PublishVersion", func() (*lambda.PublishVersionOutput, error) { return c.in.PublishVersion(ctx, in, o...) })
}

func (c *lambdaClient) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, o ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	return do(ctx, c.w, "CreateAlias", func() (*lambda.CreateAliasOutput, error) { return c.in.CreateAlias(ctx, in, o...) })
}

func (c *lambdaClient) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	return do(ctx, c.w, "UpdateAlias", func() (*lambda.UpdateAliasOutput, error) { return c.in.UpdateAlias(ctx, in, o...) })
}

func (c *lambdaClient) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	return do(ctx, c.w, "PutFunctionConcurrency", func() (*lambda.PutFunctionConcurrencyOutput, error) {
		return c.in.PutFunctionConcurrency(ctx, in, o...)
	})
}

func (c *lambdaClient) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	return do(ctx, c.w, "DeleteFunctionConcurrency", func() (*lambda.DeleteFunctionConcurrencyOutput, error) {
		return c.in.DeleteFunctionConcurrency(ctx, in, o...)
	})
}

func (c *lambdaClient) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	return do(ctx, c.w, "PutProvisionedConcurrencyConfig", func() (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
		return c.in.PutProvisionedConcurrencyConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	return do(ctx, c.w, "DeleteProvisionedConcurrencyConfig", func() (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
		return c.in.DeleteProvisionedConcurrencyConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	return do(ctx, c.w, "PutFunctionEventInvokeConfig", func() (*lambda.PutFunctionEventInvokeConfigOutput, error) {
		return c.in.PutFunctionEventInvokeConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	return do(ctx, c.w, "DeleteFunctionEventInvokeConfig", func() (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
		return c.in.DeleteFunctionEventInvokeConfig(ctx, in, o...)
	})
}

func (c *lambdaClient) TagResource(ctx context.Context, in *lambda.TagResourceInput, o ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	return do(ctx, c.w, "TagResource", func() (*lambda.TagResourceOutput, error) { return c.in.TagResource(ctx, in, o...) })
}

func (c *lambdaClient) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, o ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	return do(ctx, c.w, "UntagResource", func() (*lambda.UntagResourceOutput, error) { return c.in.UntagResource(ctx, in, o...) })
}

// WrapAliasLister limits ListAliases.
func WrapAliasLister(l *Limiter, inner awsapi.LambdaAliasLister) awsapi.LambdaAliasLister {
	return &aliasLister{w: &wrapper{l: l}, in: inner}
}

type aliasLister struct {
	w  *wrapper
	in awsapi.LambdaAliasLister
}

func (c *aliasLister) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, o ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	return do(ctx, c.w, "ListAliases", func() (*lambda.ListAliasesOutput, error) { return c.in.ListAliases(ctx, in, o...) })
}

// WrapPermissions limits AddPermission and RemovePermission (control plane).
func WrapPermissions(l *Limiter, inner awsapi.LambdaPermissions) awsapi.LambdaPermissions {
	return &permissions{w: &wrapper{l: l}, in: inner}
}

type permissions struct {
	w  *wrapper
	in awsapi.LambdaPermissions
}

func (c *permissions) AddPermission(ctx context.Context, in *lambda.AddPermissionInput, o ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	return do(ctx, c.w, "AddPermission", func() (*lambda.AddPermissionOutput, error) { return c.in.AddPermission(ctx, in, o...) })
}

func (c *permissions) RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput, o ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	return do(ctx, c.w, "RemovePermission", func() (*lambda.RemovePermissionOutput, error) { return c.in.RemovePermission(ctx, in, o...) })
}

// WrapTriggers limits the event source mapping calls (control plane) and GetPolicy
// (its own class).
func WrapTriggers(l *Limiter, inner TriggerAPI) TriggerAPI {
	return &triggers{w: &wrapper{l: l}, in: inner}
}

type triggers struct {
	w  *wrapper
	in TriggerAPI
}

func (c *triggers) ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, o ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return do(ctx, c.w, "ListEventSourceMappings", func() (*lambda.ListEventSourceMappingsOutput, error) {
		return c.in.ListEventSourceMappings(ctx, in, o...)
	})
}

func (c *triggers) CreateEventSourceMapping(ctx context.Context, in *lambda.CreateEventSourceMappingInput, o ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error) {
	return do(ctx, c.w, "CreateEventSourceMapping", func() (*lambda.CreateEventSourceMappingOutput, error) {
		return c.in.CreateEventSourceMapping(ctx, in, o...)
	})
}

func (c *triggers) UpdateEventSourceMapping(ctx context.Context, in *lambda.UpdateEventSourceMappingInput, o ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error) {
	return do(ctx, c.w, "UpdateEventSourceMapping", func() (*lambda.UpdateEventSourceMappingOutput, error) {
		return c.in.UpdateEventSourceMapping(ctx, in, o...)
	})
}

func (c *triggers) DeleteEventSourceMapping(ctx context.Context, in *lambda.DeleteEventSourceMappingInput, o ...func(*lambda.Options)) (*lambda.DeleteEventSourceMappingOutput, error) {
	return do(ctx, c.w, "DeleteEventSourceMapping", func() (*lambda.DeleteEventSourceMappingOutput, error) {
		return c.in.DeleteEventSourceMapping(ctx, in, o...)
	})
}

func (c *triggers) GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, o ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	return do(ctx, c.w, "GetPolicy", func() (*lambda.GetPolicyOutput, error) { return c.in.GetPolicy(ctx, in, o...) })
}

type invoker struct {
	w  *wrapper
	in awsapi.LambdaInvoker
}

func (c *invoker) Invoke(ctx context.Context, in *lambda.InvokeInput, o ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	return do(ctx, c.w, "Invoke", func() (*lambda.InvokeOutput, error) { return c.in.Invoke(ctx, in, o...) })
}
