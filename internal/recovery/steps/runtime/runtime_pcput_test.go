package runtime_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
)

const deleteMethod = "DeleteProvisionedConcurrencyConfig"

// hooked wraps the fake Lambda to run code at the exact points where the race of the provisioned
// concurrency happens: after the step read the config (afterGet) and right before it sends the
// Put (beforePut).
type hooked struct {
	awsapi.Lambda
	afterGet  func()
	beforePut func()
}

func (h *hooked) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	out, err := h.Lambda.GetProvisionedConcurrencyConfig(ctx, in, o...)
	if h.afterGet != nil {
		f := h.afterGet
		h.afterGet = nil // once
		f()
	}
	return out, err
}

func (h *hooked) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	if h.beforePut != nil {
		h.beforePut()
	}
	return h.Lambda.PutProvisionedConcurrencyConfig(ctx, in, o...)
}

// raceEnv has a READY provisioned concurrency of 1 on the alias and a second version ready to move to:
// the alias is NOT moved yet. moveAlias moves it (the fake then re-provisions: IN_PROGRESS for
// readyAfter reads).
func raceEnv(t *testing.T, readyAfter int) (e *env, h *hooked, moveAlias func()) {
	t.Helper()
	e = newEnv(t)
	ctx := t.Context()
	f := aws.String(fnName)
	e.lam.SetUpdateSettleReads(0)
	if _, err := e.lam.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{
		FunctionName: f, Qualifier: aws.String(aliasName), ProvisionedConcurrentExecutions: i32(1)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: f, Description: aws.String("v2")}); err != nil {
		t.Fatal(err)
	}
	pub, err := e.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: f})
	if err != nil {
		t.Fatal(err)
	}
	if got := e.requested(); got != 1 { // READY
		t.Fatalf("requested = %d", got)
	}
	e.lam.SetProvisionedReadyAfter(readyAfter)
	h = &hooked{Lambda: e.lam}
	e.steps.Lambda = h
	to := pub.Version
	moveAlias = func() {
		if _, err := e.lam.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: f, Name: aws.String(aliasName), FunctionVersion: to}); err != nil {
			t.Error(err)
		}
		// the next move goes back to the first version, and so on
		if aws.ToString(to) == "1" {
			to = aws.String("2")
		} else {
			to = aws.String("1")
		}
	}
	// The first move goes to the published version; the alias is on 1 now.
	return e, h, moveAlias
}

func countGuards(e *env) *int {
	n := new(int)
	e.steps.Guard = func() error { *n++; return nil }
	return n
}

// THE RACE: the step reads READY, then the alias move triggers the re-provisioning, and the Put gets the
// 400 that AWS gives during IN_PROGRESS. The 400 is not final: the step reads the config again, waits for
// READY, calls the Guard and sends the Put again.
func TestProvisionedConcurrencyPutRejectedByTheRaceWaitsAndResends(t *testing.T) {
	t.Parallel()
	e, h, move := raceEnv(t, 3)
	h.afterGet = move
	guards := countGuards(e)
	runOK(t, e, must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
	if got := e.lam.CallCount(putMethod); got != 3 { // the setup Put, the rejected one and the resend
		t.Fatalf("Put calls = %d, want 3", got)
	}
	if *guards != 1 {
		t.Fatalf("guards = %d, want 1 right before the resend", *guards)
	}
	if e.clock.slept() == 0 {
		t.Fatal("the step resent without waiting for READY")
	}
	if got := e.requested(); got != 2 {
		t.Fatalf("requested = %d, want 2", got)
	}
}

// The Guard refusal before the resend stops it: nothing more is sent.
func TestProvisionedConcurrencyResendAfterTheRaceIsGuarded(t *testing.T) {
	t.Parallel()
	e, h, move := raceEnv(t, 3)
	h.afterGet = move
	refused := errors.New("lease lost")
	e.steps.Guard = func() error { return refused }
	puts := e.lam.CallCount(putMethod)
	_, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
	if !errors.Is(err, refused) {
		t.Fatalf("err = %v", err)
	}
	if got := e.lam.CallCount(putMethod) - puts; got != 1 {
		t.Fatalf("Put calls = %d, want only the rejected one", got)
	}
}

// A real validation error (the config is READY, FAILED or absent) is NOT retried: it is returned as before.
func TestProvisionedConcurrencyValidationErrorWithoutProvisioningIsFinal(t *testing.T) {
	t.Parallel()
	bad := func() error {
		return &lambdatypes.InvalidParameterValueException{Message: aws.String("a real validation error")}
	}
	for name, prepare := range map[string]func(e *env){
		"READY":  func(e *env) { e.lam.SetProvisionedReadyAfter(0) },
		"absent": func(e *env) {},
		"FAILED": func(e *env) {
			if err := e.lam.SetProvisionedStatus(fnName, aliasName, lambdatypes.ProvisionedConcurrencyStatusEnumFailed, "no capacity"); err != nil {
				e.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			if name != "absent" {
				if _, err := e.lam.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
					FunctionName: aws.String(fnName), Qualifier: aws.String(aliasName), ProvisionedConcurrentExecutions: i32(1)}); err != nil {
					t.Fatal(err)
				}
			}
			prepare(e)
			guards := countGuards(e)
			puts := e.lam.CallCount(putMethod)
			e.lam.RejectNext(putMethod, bad())
			_, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
			var inv *lambdatypes.InvalidParameterValueException
			if !errors.As(err, &inv) {
				t.Fatalf("err = %v, want the validation error", err)
			}
			if got := e.step(1).Status; got != model.StepFailed {
				t.Fatalf("status = %s, want FAILED", got)
			}
			if got := e.lam.CallCount(putMethod) - puts; got != 1 || *guards != 0 || e.clock.slept() != 0 {
				t.Fatalf("Put calls = %d, guards = %d, sleeps = %d: a final error is not resent, waited for or guarded", got, *guards, e.clock.slept())
			}
		})
	}
}

// The config stays IN_PROGRESS for good: the wait ends at PollTimeout with ErrProvisionedTimeout
// (class validation, FAILED, rolls back), never an endless loop.
func TestProvisionedConcurrencyPutRejectedWhileNeverReadyTimesOut(t *testing.T) {
	t.Parallel()
	e, h, move := raceEnv(t, 100000)
	h.afterGet = move
	guards := countGuards(e)
	puts := e.lam.CallCount(putMethod)
	_, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
	if !errors.Is(err, runtime.ErrProvisionedTimeout) {
		t.Fatalf("err = %v, want ErrProvisionedTimeout", err)
	}
	if got := e.step(1).Status; got != model.StepFailed {
		t.Fatalf("status = %s, want FAILED", got)
	}
	if got := e.lam.CallCount(putMethod) - puts; got != 1 || *guards != 0 {
		t.Fatalf("Put calls = %d, guards = %d: nothing may be resent while it is not READY", got, *guards)
	}
	if got := e.clock.slept(); got != 12 { // 60 s window, 5 s interval
		t.Fatalf("slept %d times, want 12", got)
	}
}

// Every Put meets a config that re-provisioned again: at most 3 attempts in all (as the "Alias with weights"
// resend), the Guard before each resend, then ErrProvisionedTimeout.
func TestProvisionedConcurrencyPutRejectedEveryTimeIsBounded(t *testing.T) {
	t.Parallel()
	e, h, move := raceEnv(t, 1)
	h.afterGet = move
	h.beforePut = func() {
		if e.lam.CallCount(putMethod) < 12 { // a safety stop for the test; the code must stop at 3 attempts
			// make sure the config is IN_PROGRESS again right before every Put after the first
			move()
		}
	}
	guards := countGuards(e)
	puts := e.lam.CallCount(putMethod)
	_, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
	if !errors.Is(err, runtime.ErrProvisionedTimeout) {
		t.Fatalf("err = %v, want ErrProvisionedTimeout", err)
	}
	if got := e.lam.CallCount(putMethod) - puts; got != 3 || *guards != 2 {
		t.Fatalf("Put calls = %d (want 3), guards = %d (want 2)", got, *guards)
	}
	if got := e.step(1).Status; got != model.StepFailed {
		t.Fatalf("status = %s, want FAILED", got)
	}
}

// The Guard runs before EVERY resend, not only the first: the Put keeps being rejected, the Guard lets
// the first resend through and refuses the second. The step returns the guard error and sends no further Put.
func TestProvisionedConcurrencyGuardRefusingTheSecondResendStopsIt(t *testing.T) {
	t.Parallel()
	e, h, move := raceEnv(t, 1)
	h.afterGet = move
	h.beforePut = func() {
		if e.lam.CallCount(putMethod) < 12 { // safety stop; the Guard must stop it first
			move()
		}
	}
	refused := errors.New("lease lost")
	guards := 0
	e.steps.Guard = func() error {
		guards++
		if guards == 2 {
			return refused
		}
		return nil
	}
	puts := e.lam.CallCount(putMethod)
	_, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(2))))
	if !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the guard error", err)
	}
	if got := e.lam.CallCount(putMethod) - puts; got != 2 || guards != 2 {
		t.Fatalf("Put calls = %d (want 2), guards = %d (want 2): no Put after the refusing Guard", got, guards)
	}
}

// Delete is not measured; the same rule applies if AWS answers it with the same 400.
func TestProvisionedConcurrencyDeleteRejectedByTheRaceWaitsAndResends(t *testing.T) {
	t.Parallel()
	e, h, move := raceEnv(t, 3)
	h.afterGet = move
	e.lam.RejectNext(deleteMethod, &lambdatypes.InvalidParameterValueException{Message: aws.String("being updated")})
	guards := countGuards(e)
	runOK(t, e, must(e.steps.ProvisionedConcurrency(fnName, aliasName, nil)))
	if got := e.lam.CallCount(deleteMethod); got != 2 {
		t.Fatalf("Delete calls = %d, want 2", got)
	}
	if *guards != 1 || e.clock.slept() == 0 {
		t.Fatalf("guards = %d, sleeps = %d: the resend must wait and be guarded", *guards, e.clock.slept())
	}
	if n := e.lam.ProvisionedConfigCount(fnName); n != 0 {
		t.Fatalf("configs = %d", n)
	}
}

func TestProvisionedConcurrencyDeleteValidationErrorWithoutProvisioningIsFinal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.lam.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(fnName), Qualifier: aws.String(aliasName), ProvisionedConcurrentExecutions: i32(1)}); err != nil {
		t.Fatal(err)
	}
	e.lam.RejectNext(deleteMethod, &lambdatypes.InvalidParameterValueException{Message: aws.String("a real error")})
	_, err := e.engine().Run(t.Context(), must(e.steps.ProvisionedConcurrency(fnName, aliasName, nil)))
	if err == nil {
		t.Fatal("expected an error")
	}
	if got := e.lam.CallCount(deleteMethod); got != 1 {
		t.Fatalf("Delete calls = %d, want 1", got)
	}
}
