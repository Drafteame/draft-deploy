package runtime_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// mutations counts the mutating calls (the ones rule 5 guards).
type mutations struct {
	awsapi.Lambda
	n int
}

func (m *mutations) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	m.n++
	return m.Lambda.PutFunctionConcurrency(ctx, in, o...)
}

func (m *mutations) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	m.n++
	return m.Lambda.DeleteFunctionConcurrency(ctx, in, o...)
}

func (m *mutations) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	m.n++
	return m.Lambda.PutProvisionedConcurrencyConfig(ctx, in, o...)
}

func (m *mutations) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	m.n++
	return m.Lambda.DeleteProvisionedConcurrencyConfig(ctx, in, o...)
}

func (m *mutations) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	m.n++
	return m.Lambda.PutFunctionEventInvokeConfig(ctx, in, o...)
}

func (m *mutations) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	m.n++
	return m.Lambda.DeleteFunctionEventInvokeConfig(ctx, in, o...)
}

func (m *mutations) TagResource(ctx context.Context, in *lambda.TagResourceInput, o ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	m.n++
	return m.Lambda.TagResource(ctx, in, o...)
}

func (m *mutations) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, o ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	m.n++
	return m.Lambda.UntagResource(ctx, in, o...)
}

// The engine guards the lease once, right before Call. So a Call that mutates
// twice sends the second mutation unguarded (rule 5). Every spec of the package
// must mutate at most once per Call.
func TestEveryCallMakesAtMostOneMutation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	m := &mutations{Lambda: e.lam}
	e.steps.Lambda = m
	arn := fakes.FunctionARN(fnName)
	tagSteps, err := e.steps.TagSteps(arn, map[string]string{"a": "1", "b": "2"}, []string{"x", "y"})
	if err != nil || len(tagSteps) != 2 {
		t.Fatalf("TagSteps: %d %v", len(tagSteps), err)
	}
	all := map[string]engine.Spec{
		"reserved set":        must(e.steps.ReservedConcurrency(fnName, i32(3))),
		"reserved remove":     must(e.steps.ReservedConcurrency(fnName, nil)),
		"provisioned set":     must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(3))),
		"provisioned remove":  must(e.steps.ProvisionedConcurrency(fnName, aliasName, nil)),
		"async set":           must(e.steps.AsyncInvoke(fnName, aliasName, map[string]string{runtime.AsyncMaxRetryAttempts: "1"})),
		"async remove":        must(e.steps.AsyncInvoke(fnName, aliasName, nil)),
		"tags set (steps)":    tagSteps[0],
		"tags remove (steps)": tagSteps[1],
		"tags set":            must(e.steps.TagsSet(arn, map[string]string{"c": "3"})),
		"tags remove":         must(e.steps.TagsRemove(arn, []string{"c"})),
	}
	for name, sp := range all {
		m.n = 0
		if _, err := sp.Call(t.Context()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if m.n != 1 {
			t.Errorf("%s: %d mutating calls in one Call, want exactly 1 (one Guard per mutation)", name, m.n)
		}
	}
}

func TestVerifyDoesNotMutate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	m := &mutations{Lambda: e.lam}
	e.steps.Lambda = m
	arn := fakes.FunctionARN(fnName)
	for _, sp := range []engine.Spec{
		must(e.steps.ReservedConcurrency(fnName, i32(3))),
		must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(3))),
		must(e.steps.AsyncInvoke(fnName, aliasName, map[string]string{runtime.AsyncMaxRetryAttempts: "1"})),
		must(e.steps.TagsSet(arn, map[string]string{"c": "3"})),
		must(e.steps.TagsRemove(arn, []string{"c"})),
	} {
		if _, _, err := sp.Verify(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if m.n != 0 {
		t.Fatalf("verify made %d mutations", m.n)
	}
}

// --- provisioned: verify and wait edge cases ---------------------------------

func TestProvisionedVerifyWithNoConfigIsNotApplied(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if verify(t, must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5)))) {
		t.Fatal("no config in AWS: not applied")
	}
}

// staleRead answers READY with another value: a read that still shows the
// previous config right after the Put.
type staleRead struct {
	awsapi.Lambda
	requested int32
}

func (s *staleRead) GetProvisionedConcurrencyConfig(_ context.Context, _ *lambda.GetProvisionedConcurrencyConfigInput, _ ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	return &lambda.GetProvisionedConcurrencyConfigOutput{
		RequestedProvisionedConcurrentExecutions: aws.Int32(s.requested),
		Status:                                   lambdatypes.ProvisionedConcurrencyStatusEnumReady,
	}, nil
}

func TestReadyWithAnotherValueIsNeverConfirmed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.steps.Lambda = &staleRead{Lambda: e.lam, requested: 3}
	spec := must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5)))
	if verify(t, spec) {
		t.Fatal("READY with 3 is not the requested 5")
	}
	if e.clock.slept() != 12 {
		t.Fatalf("a stale value keeps polling until the timeout: slept %d", e.clock.slept())
	}
	_, err := e.engine().Run(t.Context(), spec)
	if !errors.Is(err, runtime.ErrProvisionedTimeout) {
		t.Fatalf("err = %v, want a timeout, not CONFIRMED", err)
	}
	if got := e.step(1).Status; got != model.StepFailed {
		t.Fatalf("status = %s", got)
	}
}

func TestProvisionedDeleteNotFoundIsSuccessAndOtherErrorsPropagate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	del := must(e.steps.ProvisionedConcurrency(fnName, aliasName, nil))
	if _, err := del.Call(t.Context()); err != nil { // no config: already removed
		t.Fatalf("not found must be success: %v", err)
	}
	e.lam.RejectNext("DeleteProvisionedConcurrencyConfig", &lambdatypes.ServiceException{Message: aws.String("boom")})
	if _, err := del.Call(t.Context()); err == nil {
		t.Fatal("another error must propagate")
	}
	// A missing function is not "already removed".
	ghost := must(e.steps.ProvisionedConcurrency("ghost", aliasName, nil))
	if _, err := ghost.Call(t.Context()); err == nil {
		t.Fatal("a missing function must propagate")
	}
}

func TestNegativeAndBoundaryValues(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps.ReservedConcurrency(fnName, i32(-1)); !errors.Is(err, runtime.ErrInvalid) {
		t.Fatalf("-1 reserved: %v", err)
	}
	if _, err := e.steps.ReservedConcurrency(fnName, i32(0)); err != nil {
		t.Fatalf("0 reserved is valid: %v", err)
	}
	if _, err := e.steps.ProvisionedConcurrency(fnName, aliasName, i32(-1)); !errors.Is(err, runtime.ErrInvalid) {
		t.Fatalf("-1 provisioned: %v", err)
	}
	if _, err := e.steps.ProvisionedConcurrency(fnName, aliasName, i32(1)); err != nil {
		t.Fatalf("1 provisioned is valid: %v", err)
	}
}

func TestPollDefaults(t *testing.T) {
	t.Parallel()
	if runtime.DefaultPollInterval != 5*time.Second || runtime.DefaultPollTimeout != 15*time.Minute {
		t.Fatalf("defaults = %v, %v", runtime.DefaultPollInterval, runtime.DefaultPollTimeout)
	}
	e := newEnv(t)
	e.lam.SetProvisionedReadyAfter(100000)
	start := e.clock.Now()
	steps := &runtime.Steps{Lambda: e.lam, Clock: e.clock} // no interval, no timeout
	_, err := e.engine().Run(t.Context(), must(steps.ProvisionedConcurrency(fnName, aliasName, i32(5))))
	if !errors.Is(err, runtime.ErrProvisionedTimeout) {
		t.Fatalf("err = %v", err)
	}
	if got := e.clock.Now().Sub(start); got != 15*time.Minute {
		t.Fatalf("waited %v, want the 15 min default", got)
	}
	if got := e.clock.slept(); got != 180 {
		t.Fatalf("polled with %d sleeps, want 180 (5 s interval)", got)
	}
}
