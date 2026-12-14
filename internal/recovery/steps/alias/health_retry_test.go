package alias_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// failingInvoke answers its n-th call (and the m-1 after it) with err and every other one as the inner client does.
type failingInvoke struct {
	inner awsapi.LambdaInvoker
	n, m  int
	err   error
	mu    sync.Mutex
	calls int
}

func (f *failingInvoke) Invoke(ctx context.Context, in *lambda.InvokeInput, o ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	f.mu.Lock()
	f.calls++
	hit := f.calls >= f.n && f.calls < f.n+max(f.m, 1)
	f.mu.Unlock()
	if hit {
		return nil, f.err
	}
	return f.inner.Invoke(ctx, in, o...)
}

// The in-place retry of a throttled Invoke during the wait waits at least the Retry-After AWS gave.
func TestHealthcheckInPlaceRetryHonoursRetryAfter(t *testing.T) {
	t.Parallel()
	for after, want := range map[string]time.Duration{"7": 7 * time.Second, "3600": time.Minute} { // bounded to a minute
		e := newEnv(t, false)
		e.cw.set(e.green, 0, 1000)
		th := &failingInvoke{inner: e.lam, n: 3, err: &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String(after)}}
		b := alias.Baseline{BlueVersion: e.blue, Traffic: telemetry.TrafficWithTraffic}
		if err := e.controller(th).ValidateStage(t.Context(), e.params(true), b, time.Minute); err != nil {
			t.Fatal(err)
		}
		if len(e.clock.Sleeps) != 2 || e.clock.Sleeps[0] != want {
			t.Fatalf("Retry-After %s: sleeps = %v, want %v before the retry (the backoff alone is 100 ms) and then the wait", after, e.clock.Sleeps, want)
		}
	}
}

// Only a THROTTLE is sent again in place: a 5xx (or a timeout) of an Invoke may have run the function, so it is
// a failed healthcheck, not a second invocation.
func TestHealthcheckDoesNotInvokeAgainAfterANonThrottleError(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.cw.set(e.green, 0, 1000)
	th := &failingInvoke{inner: e.lam, n: 3, err: &lambdatypes.ServiceException{Message: aws.String("boom")}}
	b := alias.Baseline{BlueVersion: e.blue, Traffic: telemetry.TrafficWithTraffic}
	err := e.controller(th).ValidateStage(t.Context(), e.params(true), b, time.Minute)
	if !errors.Is(err, alias.ErrHealthcheck) || th.calls != 3 { // alias, green, the one that failed
		t.Fatalf("err = %v after %d invokes, want the healthcheck failure after exactly 3", err, th.calls)
	}
}
