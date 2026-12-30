// Package lambdaclient builds the Lambda client of every deploy command: the SDK client of awsclient behind
// the process Limiter. EVERY call, read or write, goes through the Limiter; a throttled read is sent again (12
// attempts, equal jitter, Retry-After honoured, each attempt paced); the SDK's own retryer is off (it would
// retry where the Limiter cannot see) and a write gets one attempt: the engine owns the retries of what mutates.
//
// It lives under internal/recovery so that the default deploy path, which may not depend on the recovery
// packages, is handed its client by internal/actions instead of building one.
package lambdaclient

import (
	"context"
	"sync"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

var (
	procMu       sync.Mutex
	procLimiter  *ratelimit.Limiter
	procParallel int
	retired      []*ratelimit.Limiter // Limiters LimiterFor replaced: their counters still belong to the summary
)

// ProcessLimiter is the one Limiter of the process (default configuration unless LimiterFor ran).
// Every Lambda client built without an explicit Limiter shares it, which is what makes the quota
// share of the process a real one.
func ProcessLimiter() *ratelimit.Limiter {
	procMu.Lock()
	defer procMu.Unlock()
	if procLimiter == nil {
		procLimiter, procParallel = mustLimiter(1), 1
	}
	return procLimiter
}

// LimiterFor sets the process Limiter to the share of a release of n parallel deploys and returns it.
// Idempotent: the same n returns the Limiter that is already there (and what it learned).
func LimiterFor(n int) (*ratelimit.Limiter, error) {
	procMu.Lock()
	defer procMu.Unlock()
	if procLimiter != nil && procParallel == n {
		return procLimiter, nil
	}
	l, err := ratelimit.New(ratelimit.ForParallelDeploys(n))
	if err != nil {
		return nil, err
	}
	if procLimiter != nil {
		retired = append(retired, procLimiter)
	}
	procLimiter, procParallel = l, n
	return l, nil
}

// Summary is the limiter-summary line of every API operation the process called through the process
// Limiter (see ratelimit.OpStats for what is counted); empty when no client was built. The caller logs it
// once, when the process closes.
func Summary() []string {
	procMu.Lock()
	ls := append(append([]*ratelimit.Limiter(nil), retired...), procLimiter)
	procMu.Unlock()
	if ls[len(ls)-1] == nil {
		ls = ls[:len(ls)-1]
	}
	return ratelimit.MergeSummary(ls...)
}

// Waited is the time the process's calls spent waiting at the limiter so far, summed over the calls (a call
// that waits in parallel with others adds its own wait). Zero when no client was built.
func Waited() time.Duration {
	procMu.Lock()
	ls := append([]*ratelimit.Limiter(nil), retired...)
	if procLimiter != nil {
		ls = append(ls, procLimiter)
	}
	procMu.Unlock()
	var total time.Duration
	for _, s := range ratelimit.MergeOpStats(ls...) {
		total += s.Waited
	}
	return total
}

func mustLimiter(n int) *ratelimit.Limiter {
	l, err := ratelimit.New(ratelimit.ForParallelDeploys(n))
	if err != nil {
		panic(err) // n is 1: ForParallelDeploys(1) is always valid
	}
	return l
}

// Lambda is the Lambda client of the recoverable mode and of every read-only command: through l (nil:
// the process Limiter), reads retried, writes single attempt (the engine owns them).
func Lambda(cfg awssdk.Config, l *ratelimit.Limiter, opts ...ratelimit.Option) *ratelimit.Client {
	if l == nil {
		l = ProcessLimiter()
	}
	return ratelimit.Wrap(l, awsclient.LambdaSingleAttempt(cfg), opts...)
}

// ClassicLambda is the Lambda client of the classic deployer, which has no engine above it. Every call
// goes through the Limiter and the reads are retried like Lambda's; the WRITES keep the SDK retryer of cfg
// (what the classic deploy always had: the config of Tune unless the caller chose one), because nothing
// else repeats a throttled write there. A write the SDK repeats is invisible to the Limiter after its first
// attempt; that is the price of keeping the semantics of the classic path.
func ClassicLambda(cfg awssdk.Config, l *ratelimit.Limiter, opts ...ratelimit.Option) *ratelimit.Client {
	if l == nil {
		l = ProcessLimiter()
	}
	reads := awsclient.LambdaSingleAttempt(cfg)
	writes := awsclient.LambdaSDK(cfg)
	return ratelimit.Wrap(l, classicLambda{reads: reads, writes: writes, invoke: awsclient.LambdaSDKDefault(cfg)}, opts...)
}

// classicLambda sends the reads to the client without retries (the decorator retries them) and the
// writes to the client with the SDK retryer. Invoke (the healthcheck) keeps the SDK default of 3 attempts it always had.
type classicLambda struct{ reads, writes, invoke *lambda.Client }

func (c classicLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return c.reads.GetFunction(ctx, in, o...)
}

func (c classicLambda) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return c.reads.GetAlias(ctx, in, o...)
}

func (c classicLambda) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	return c.reads.ListVersionsByFunction(ctx, in, o...)
}

func (c classicLambda) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	return c.reads.GetFunctionConcurrency(ctx, in, o...)
}

func (c classicLambda) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	return c.reads.GetProvisionedConcurrencyConfig(ctx, in, o...)
}

func (c classicLambda) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	return c.reads.GetFunctionEventInvokeConfig(ctx, in, o...)
}

func (c classicLambda) ListTags(ctx context.Context, in *lambda.ListTagsInput, o ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	return c.reads.ListTags(ctx, in, o...)
}

func (c classicLambda) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, o ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	return c.reads.ListAliases(ctx, in, o...)
}

func (c classicLambda) ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, o ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return c.reads.ListEventSourceMappings(ctx, in, o...)
}

func (c classicLambda) GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, o ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	return c.reads.GetPolicy(ctx, in, o...)
}

func (c classicLambda) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, o ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	return c.writes.CreateFunction(ctx, in, o...)
}

func (c classicLambda) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	return c.writes.DeleteFunction(ctx, in, o...)
}

func (c classicLambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	return c.writes.UpdateFunctionCode(ctx, in, o...)
}

func (c classicLambda) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	return c.writes.UpdateFunctionConfiguration(ctx, in, o...)
}

func (c classicLambda) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	return c.writes.PublishVersion(ctx, in, o...)
}

func (c classicLambda) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, o ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	return c.writes.CreateAlias(ctx, in, o...)
}

func (c classicLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	return c.writes.UpdateAlias(ctx, in, o...)
}

func (c classicLambda) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	return c.writes.PutFunctionConcurrency(ctx, in, o...)
}

func (c classicLambda) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	return c.writes.DeleteFunctionConcurrency(ctx, in, o...)
}

func (c classicLambda) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	return c.writes.PutProvisionedConcurrencyConfig(ctx, in, o...)
}

func (c classicLambda) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	return c.writes.DeleteProvisionedConcurrencyConfig(ctx, in, o...)
}

func (c classicLambda) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	return c.writes.PutFunctionEventInvokeConfig(ctx, in, o...)
}

func (c classicLambda) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	return c.writes.DeleteFunctionEventInvokeConfig(ctx, in, o...)
}

func (c classicLambda) TagResource(ctx context.Context, in *lambda.TagResourceInput, o ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	return c.writes.TagResource(ctx, in, o...)
}

func (c classicLambda) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, o ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	return c.writes.UntagResource(ctx, in, o...)
}

func (c classicLambda) CreateEventSourceMapping(ctx context.Context, in *lambda.CreateEventSourceMappingInput, o ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error) {
	return c.writes.CreateEventSourceMapping(ctx, in, o...)
}

func (c classicLambda) UpdateEventSourceMapping(ctx context.Context, in *lambda.UpdateEventSourceMappingInput, o ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error) {
	return c.writes.UpdateEventSourceMapping(ctx, in, o...)
}

func (c classicLambda) DeleteEventSourceMapping(ctx context.Context, in *lambda.DeleteEventSourceMappingInput, o ...func(*lambda.Options)) (*lambda.DeleteEventSourceMappingOutput, error) {
	return c.writes.DeleteEventSourceMapping(ctx, in, o...)
}

func (c classicLambda) AddPermission(ctx context.Context, in *lambda.AddPermissionInput, o ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	return c.writes.AddPermission(ctx, in, o...)
}

func (c classicLambda) RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput, o ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	return c.writes.RemovePermission(ctx, in, o...)
}

func (c classicLambda) Invoke(ctx context.Context, in *lambda.InvokeInput, o ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	return c.invoke.Invoke(ctx, in, o...)
}

var _ ratelimit.Full = classicLambda{}

var _ awsclient.LambdaAPI = (*ratelimit.Client)(nil)
