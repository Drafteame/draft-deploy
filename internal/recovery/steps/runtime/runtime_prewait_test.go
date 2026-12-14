package runtime_test

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
)

const (
	putMethod = "PutProvisionedConcurrencyConfig"
	getMethod = "GetProvisionedConcurrencyConfig"
)

// moved puts a READY provisioned concurrency of 1 on the alias and moves the alias to a second
// version, which re-provisions it: the config reports IN_PROGRESS for readyAfter reads.
func (e *env) moved(readyAfter int) {
	e.t.Helper()
	ctx := e.t.Context()
	f := aws.String(fnName)
	e.lam.SetUpdateSettleReads(0)
	if _, err := e.lam.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{
		FunctionName: f, Qualifier: aws.String(aliasName), ProvisionedConcurrentExecutions: i32(1)}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.lam.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: f, Description: aws.String("v2")}); err != nil {
		e.t.Fatal(err)
	}
	pub, err := e.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: f})
	if err != nil {
		e.t.Fatal(err)
	}
	e.lam.SetProvisionedReadyAfter(readyAfter)
	if _, err := e.lam.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: f, Name: aws.String(aliasName), FunctionVersion: pub.Version}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) requested() int32 {
	e.t.Helper()
	out, err := e.lam.GetProvisionedConcurrencyConfig(e.t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(fnName), Qualifier: aws.String(aliasName)})
	if err != nil {
		e.t.Fatal(err)
	}
	return aws.ToInt32(out.RequestedProvisionedConcurrentExecutions)
}

// After an alias move the config is IN_PROGRESS. AWS refuses a Put then with a 400 (measured; the fake
// does it by default, the switch picks another error): the step waits for READY before the Put, with a guard right before it.
func TestProvisionedConcurrencyWaitsForTheReprovisioningBeforeAChangedPut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.moved(3)
	e.lam.SetRejectPutDuringProvisioning("ResourceConflictException")
	guards := 0
	e.steps.Guard = func() error { guards++; return nil }
	puts := e.lam.CallCount(putMethod)
	runOK(t, e, must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
	if got := e.lam.CallCount(putMethod) - puts; got != 1 {
		t.Fatalf("Put calls = %d, want 1 (sent once the config was READY)", got)
	}
	if got := e.requested(); got != 2 {
		t.Fatalf("requested = %d, want 2", got)
	}
	if e.clock.slept() == 0 {
		t.Fatal("the step did not wait for the re-provisioning")
	}
	if guards != 1 {
		t.Fatalf("guards = %d, want 1 right before the Put that followed the wait", guards)
	}
}

func TestProvisionedConcurrencyNeverReadyBeforeThePutTimesOutWithoutPutting(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.moved(100000)
	puts := e.lam.CallCount(putMethod)
	_, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
	if !errors.Is(err, runtime.ErrProvisionedTimeout) {
		t.Fatalf("err = %v, want ErrProvisionedTimeout", err)
	}
	if got := e.step(1).Status; got != model.StepFailed {
		t.Fatalf("status = %s, want FAILED (rolls back)", got)
	}
	if got := e.lam.CallCount(putMethod) - puts; got != 0 {
		t.Fatalf("the step sent %d Puts while the config never left IN_PROGRESS", got)
	}
	if got := e.clock.slept(); got != 12 { // 60 s window, 5 s interval
		t.Fatalf("slept %d times, want 12", got)
	}
}

// With no config, or one that is READY, the step makes the one read of the check and does not sleep.
func TestProvisionedConcurrencyDoesNotWaitWhenThereIsNothingToWaitFor(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(e *env){
		"no config": func(*env) {},
		"READY": func(e *env) {
			e.moved(0)
			e.requested() // the first read after the move turns it READY
			e.requested()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			prepare(e)
			e.lam.SetProvisionedReadyAfter(0)
			reads, guards := e.lam.CallCount(getMethod), 0
			e.steps.Guard = func() error { guards++; return nil }
			runOK(t, e, must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
			// one read before the Put, one that finds READY after it
			if got := e.lam.CallCount(getMethod) - reads; got != 2 {
				t.Fatalf("reads = %d, want 2", got)
			}
			if e.clock.slept() != 0 || guards != 0 {
				t.Fatalf("slept %d times, %d extra guards: nothing to wait for", e.clock.slept(), guards)
			}
		})
	}
}

func TestProvisionedConcurrencyRemovalWaitsForTheReprovisioning(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.moved(3)
	guards := 0
	e.steps.Guard = func() error { guards++; return nil }
	runOK(t, e, must(e.steps.ProvisionedConcurrency(fnName, aliasName, nil)))
	if n := e.lam.ProvisionedConfigCount(fnName); n != 0 {
		t.Fatalf("configs = %d", n)
	}
	if e.clock.slept() == 0 || guards != 1 {
		t.Fatalf("slept %d times, %d guards: the removal must wait and then guard once", e.clock.slept(), guards)
	}
}

func TestProvisionedConcurrencyGuardRefusalAfterTheWaitSendsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.moved(3)
	refused := errors.New("lease lost")
	e.steps.Guard = func() error { return refused }
	puts := e.lam.CallCount(putMethod)
	_, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
	if !errors.Is(err, refused) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount(putMethod) != puts || e.requested() != 1 {
		t.Fatal("a Put was sent after the guard refused")
	}
}

// The legacy deployer retries a Put refused with "Alias with weights" (up to 3 attempts, waiting between them).
func TestProvisionedConcurrencyResendsAPutRefusedBecauseOfAliasWeights(t *testing.T) {
	t.Parallel()
	weights := func() error {
		return &lambdatypes.InvalidParameterValueException{Message: aws.String("Alias with weights can not be configured with provisioned concurrency")}
	}
	t.Run("one refusal then success", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		guards := 0
		e.steps.Guard = func() error { guards++; return nil }
		e.lam.RejectNext(putMethod, weights())
		runOK(t, e, must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
		if got := e.lam.CallCount(putMethod); got != 2 {
			t.Fatalf("Put calls = %d, want 2", got)
		}
		if guards != 1 || e.requested() != 2 {
			t.Fatalf("guards = %d (one before the resend), requested = %d", guards, e.requested())
		}
	})
	t.Run("three refusals fail the step", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		guards := 0
		e.steps.Guard = func() error { guards++; return nil }
		for range 3 {
			e.lam.RejectNext(putMethod, weights())
		}
		_, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
		var bad *lambdatypes.InvalidParameterValueException
		if !errors.As(err, &bad) {
			t.Fatalf("err = %v", err)
		}
		if got := e.lam.CallCount(putMethod); got != 3 || guards != 2 {
			t.Fatalf("Put calls = %d (want 3), guards = %d (want 2)", got, guards)
		}
	})
	t.Run("another 400 is not resent", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.lam.RejectNext(putMethod, &lambdatypes.InvalidParameterValueException{Message: aws.String("something else")})
		if _, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2)))); err == nil {
			t.Fatal("expected an error")
		}
		if got := e.lam.CallCount(putMethod); got != 1 {
			t.Fatalf("Put calls = %d, want 1", got)
		}
	})
}
