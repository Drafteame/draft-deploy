package ratelimit

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// ReadAPI is the Lambda surface of the READ client of the recoverable mode: the observation,
// the prune listing, the aliases and the trigger listing. *lambda.Client satisfies it.
type ReadAPI interface {
	awsapi.LambdaReader
	awsapi.LambdaAliasLister
	ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, opts ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error)
}

// ReadPolicy is how a read that AWS throttled is sent again. It is the retry policy of the
// engine (equal jitter, 200 ms, 20 s, 12 attempts for a throttle) that cannot be imported here,
// and a wait of at least the Retry-After AWS gave.
type ReadPolicy struct {
	// Attempts is the total number of attempts, the first included. Default 12.
	Attempts int
	// Base is the ceiling of the first wait (default 200 ms) and Max caps every wait (default 20 s).
	Base, Max time.Duration
	// Clock sleeps between attempts (default RealClock). Rand returns [0, 1) (default math/rand/v2).
	Clock Clock
	Rand  func() float64
}

func (p ReadPolicy) attempts() int {
	if p.Attempts > 0 {
		return p.Attempts
	}
	return 12
}

// delay is the wait after the failed-th failed attempt: equal jitter in [c/2, c],
// c = min(Max, Base * 2^(failed-1)), and never less than the Retry-After of err.
func (p ReadPolicy) delay(failed int, err error) time.Duration {
	ceil, limit := p.Base, p.Max
	if ceil <= 0 {
		ceil = 200 * time.Millisecond
	}
	if limit <= 0 {
		limit = 20 * time.Second
	}
	for i := 1; i < failed && ceil < limit; i++ {
		ceil *= 2
	}
	ceil = min(ceil, limit)
	r := rand.Float64() //nolint:gosec // jitter, not a secret
	if p.Rand != nil {
		r = min(max(p.Rand(), 0), 0.999999999)
	}
	half := ceil / 2
	d := half + time.Duration(r*float64(ceil-half))
	if ra, ok := RetryAfter(err); ok {
		d = max(d, ra)
	}
	return d
}

// ReadClient is a ReadAPI whose every call goes through the Limiter and whose throttled calls are
// sent again, each attempt through the Limiter again (so a retry is paced, and learned from, like
// any other call). It replaces the SDK's own retryer, which retries INSIDE the call where the
// Limiter neither paces nor sees it: build the underlying client with RetryMaxAttempts = 1.
// Anything but a throttle is returned as it is.
type ReadClient struct {
	l   *Limiter
	in  ReadAPI
	pol ReadPolicy
}

// WrapReads returns the read client of inner.
func WrapReads(l *Limiter, inner ReadAPI, p ReadPolicy) *ReadClient {
	if p.Clock == nil {
		p.Clock = RealClock{}
	}
	return &ReadClient{l: l, in: inner, pol: p}
}

func doRead[T any](ctx context.Context, r *ReadClient, op string, f func() (*T, error)) (*T, error) {
	for attempt := 1; ; attempt++ {
		out, err := do(ctx, r.l, op, f)
		if err == nil || !IsThrottle(err) || attempt >= r.pol.attempts() {
			return out, err
		}
		if serr := r.pol.Clock.Sleep(ctx, r.pol.delay(attempt, err)); serr != nil {
			return nil, serr
		}
	}
}

// GetFunction implements awsapi.LambdaReader.
func (r *ReadClient) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return doRead(ctx, r, "GetFunction", func() (*lambda.GetFunctionOutput, error) { return r.in.GetFunction(ctx, in, o...) })
}

// GetAlias implements awsapi.LambdaReader.
func (r *ReadClient) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return doRead(ctx, r, "GetAlias", func() (*lambda.GetAliasOutput, error) { return r.in.GetAlias(ctx, in, o...) })
}

// ListVersionsByFunction implements awsapi.LambdaReader.
func (r *ReadClient) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	return doRead(ctx, r, "ListVersionsByFunction", func() (*lambda.ListVersionsByFunctionOutput, error) {
		return r.in.ListVersionsByFunction(ctx, in, o...)
	})
}

// GetFunctionConcurrency implements awsapi.LambdaReader.
func (r *ReadClient) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	return doRead(ctx, r, "GetFunctionConcurrency", func() (*lambda.GetFunctionConcurrencyOutput, error) {
		return r.in.GetFunctionConcurrency(ctx, in, o...)
	})
}

// GetProvisionedConcurrencyConfig implements awsapi.LambdaReader.
func (r *ReadClient) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	return doRead(ctx, r, "GetProvisionedConcurrencyConfig", func() (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
		return r.in.GetProvisionedConcurrencyConfig(ctx, in, o...)
	})
}

// GetFunctionEventInvokeConfig implements awsapi.LambdaReader.
func (r *ReadClient) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	return doRead(ctx, r, "GetFunctionEventInvokeConfig", func() (*lambda.GetFunctionEventInvokeConfigOutput, error) {
		return r.in.GetFunctionEventInvokeConfig(ctx, in, o...)
	})
}

// ListTags implements awsapi.LambdaReader.
func (r *ReadClient) ListTags(ctx context.Context, in *lambda.ListTagsInput, o ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	return doRead(ctx, r, "ListTags", func() (*lambda.ListTagsOutput, error) { return r.in.ListTags(ctx, in, o...) })
}

// ListAliases implements awsapi.LambdaAliasLister.
func (r *ReadClient) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, o ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	return doRead(ctx, r, "ListAliases", func() (*lambda.ListAliasesOutput, error) { return r.in.ListAliases(ctx, in, o...) })
}

// ListEventSourceMappings implements steps/lifecycle.TriggerLister.
func (r *ReadClient) ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, o ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return doRead(ctx, r, "ListEventSourceMappings", func() (*lambda.ListEventSourceMappingsOutput, error) {
		return r.in.ListEventSourceMappings(ctx, in, o...)
	})
}
