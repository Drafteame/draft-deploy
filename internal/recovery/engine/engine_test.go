package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

func TestRunRecordsIntentThenConfirmed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	en := e.engine()
	spec := e.spec(256)
	spec.Call = func(ctx context.Context) (string, error) {
		// The INTENT is already in the ledger when AWS is called.
		if got := e.step(1); got.Status != model.StepIntent {
			t.Errorf("during the call step 1 is %s, want INTENT", got.Status)
		}
		return e.setMemory(256)(ctx)
	}
	res, err := en.Run(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	got := e.step(1)
	if got.Status != model.StepConfirmed || got.Kind != model.StepUpdatePublishedConfig || got.Desired != `{"memory":256}` ||
		got.ExecutionID != "exec-a" || got.LeaseEpoch != e.lease.Epoch {
		t.Fatalf("step row = %+v", got)
	}
	if res.Seq != 1 || res.Status != model.StepConfirmed || res.Attempts != 1 || res.RetryCount != 0 {
		t.Fatalf("result = %+v", res)
	}
	if e.memory() != 256 {
		t.Fatal("AWS was not changed")
	}
	if en.Next() != 2 {
		t.Fatalf("next = %d", en.Next())
	}
}

// Rule 5: Guard right before the AWS call, nothing in between; DynamoDB writes
// come before the guard (INTENT) and after the call (result).
func TestGuardRunsRightBeforeEveryAWSCall(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	if _, err := e.engine().Run(t.Context(), e.spec(256)); err != nil {
		t.Fatal(err)
	}
	if got, want := e.log.get(), []string{"ddb", "guard", "aws", "ddb"}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestGuardRunsBeforeEachRetryOfTheCall(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{})
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{})
	if _, err := e.engine().Run(t.Context(), e.spec(256)); err != nil {
		t.Fatal(err)
	}
	want := []string{"ddb", "guard", "aws", "guard", "aws", "guard", "aws", "ddb"}
	if got := e.log.get(); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestGuardRefusalStopsBeforeAWSAndLeavesTheIntent(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.lease.guardErr = store.ErrLeaseTooShort
	res, err := e.engine().Run(t.Context(), e.spec(256))
	if !errors.Is(err, store.ErrLeaseTooShort) {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount("UpdateFunctionConfiguration") != 0 || e.memory() != 128 {
		t.Fatal("AWS was called without a current lease")
	}
	if got := e.step(1); got.Status != model.StepIntent || res.Status != model.StepIntent {
		t.Fatalf("step = %+v result = %+v, want INTENT", got, res)
	}
}

// SPEC: a step never starts without the previous one CONFIRMED.
func TestDoesNotAdvanceWithoutThePreviousConfirmed(t *testing.T) {
	t.Parallel()
	blocked := func(t *testing.T, e *env, en *engine.Engine, wantStatus model.StepStatus) {
		t.Helper()
		calls := e.lam.CallCount("UpdateFunctionConfiguration")
		before := len(e.log.get())
		_, err := en.Run(t.Context(), e.spec(512))
		var pe *engine.PreviousNotConfirmedError
		if !errors.Is(err, engine.ErrPreviousNotConfirmed) || !errors.As(err, &pe) || pe.Seq != 1 || pe.Status != wantStatus {
			t.Fatalf("err = %v, want ErrPreviousNotConfirmed for step 1 %s", err, wantStatus)
		}
		if e.lam.CallCount("UpdateFunctionConfiguration") != calls || len(e.log.get()) != before || len(e.steps()) != 1 {
			t.Fatal("a blocked step touched AWS or the ledger")
		}
	}
	t.Run("previous UNKNOWN", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		en := e.engine()
		e.lam.LoseResponse("UpdateFunctionConfiguration", 1)
		if _, err := en.Run(t.Context(), e.spec(256)); !errors.Is(err, engine.ErrResultUnknown) {
			t.Fatalf("first step = %v", err)
		}
		blocked(t, e, en, model.StepUnknown)
	})
	t.Run("previous INTENT seen by a new process", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		e.lease.guardErr = store.ErrLeaseTooShort
		if _, err := e.engine().Run(t.Context(), e.spec(256)); err == nil {
			t.Fatal("want the guard error")
		}
		e.lease.guardErr = nil
		blocked(t, e, e.engine(), model.StepIntent) // engine.New reads the ledger
	})
	t.Run("previous FAILED", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		en := e.engine()
		e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad")})
		if _, err := en.Run(t.Context(), e.spec(256)); err == nil {
			t.Fatal("want a failed step")
		}
		blocked(t, e, en, model.StepFailed)
		// The decision taken after the failure (a retry, a rollback) is a new step.
		next := e.spec(512)
		next.AfterFailed = true
		if _, err := en.Run(t.Context(), next); err != nil {
			t.Fatalf("after failed = %v", err)
		}
		if st := e.steps(); len(st) != 2 || st[0].Status != model.StepFailed || st[1].Status != model.StepConfirmed {
			t.Fatalf("ledger = %+v (a closed step is never modified)", st)
		}
	})
	t.Run("previous CONFIRMED advances", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		en := e.engine()
		for _, mem := range []int32{256, 512, 1024} {
			if _, err := en.Run(t.Context(), e.spec(mem)); err != nil {
				t.Fatal(err)
			}
		}
		for i, s := range e.steps() {
			if s.Status != model.StepConfirmed || s.SK != model.StepSK(opID, int64(i+1)) {
				t.Fatalf("step %d = %+v", i+1, s)
			}
		}
	})
}

func TestDefiniteRejectionIsFailedAndNotRetried(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad")})
	res, err := e.engine().Run(t.Context(), e.spec(256))
	var sf *engine.StepFailedError
	if !errors.As(err, &sf) || sf.Seq != 1 {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount("UpdateFunctionConfiguration") != 1 || len(e.clock.Sleeps) != 0 || res.Status != model.StepFailed {
		t.Fatalf("calls=%d sleeps=%v res=%+v", e.lam.CallCount("UpdateFunctionConfiguration"), e.clock.Sleeps, res)
	}
	if e.step(1).Status != model.StepFailed {
		t.Fatalf("step = %+v", e.step(1))
	}
}

func TestLostResponseLeavesTheStepUnknown(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.lam.LoseResponse("UpdateFunctionConfiguration", 1)
	res, err := e.engine().Run(t.Context(), e.spec(256))
	var ue *engine.UnknownError
	if !errors.Is(err, engine.ErrResultUnknown) || !errors.As(err, &ue) || !errors.Is(err, fakes.ErrResponseLost) {
		t.Fatalf("err = %v", err)
	}
	if got := e.step(1); got.Status != model.StepUnknown || res.Status != model.StepUnknown {
		t.Fatalf("step = %+v", got)
	}
	if e.memory() != 256 {
		t.Fatal("the lost response had been applied")
	}
}

func TestVerifyResolvesAnUnknownStepOnTheSpot(t *testing.T) {
	t.Parallel()
	t.Run("applied", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		e.lam.LoseResponse("UpdateFunctionConfiguration", 1)
		spec := e.spec(256)
		spec.Verify = e.memoryIs(256)
		res, err := e.engine().Run(t.Context(), spec)
		if err != nil || res.Status != model.StepConfirmed || !res.AlreadyApplied {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		if got := e.step(1); got.Status != model.StepConfirmed || got.Revision != 2 {
			t.Fatalf("step = %+v (INTENT, UNKNOWN, CONFIRMED: three writes)", got)
		}
		if got, want := e.log.get(), []string{"ddb", "guard", "aws", "ddb", "guard", "ddb"}; !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v (the guard also precedes the read of AWS)", got, want)
		}
	})
	t.Run("not applied", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		e.lam.RejectNext("UpdateFunctionConfiguration", errors.New("connection reset by peer"))
		spec := e.spec(256)
		spec.Verify = e.memoryIs(256)
		res, err := e.engine().Run(t.Context(), spec)
		if !errors.Is(err, engine.ErrNotApplied) || res.Status != model.StepFailed {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		// The step is closed; the retry is a new step.
		next := e.spec(256)
		next.AfterFailed = true
		if _, err := e.engine().Run(t.Context(), next); err != nil {
			t.Fatal(err)
		}
		if st := e.steps(); len(st) != 2 || e.memory() != 256 {
			t.Fatalf("ledger = %+v", st)
		}
	})
	t.Run("the read fails", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		e.lam.LoseResponse("UpdateFunctionConfiguration", 1)
		spec := e.spec(256)
		spec.Verify = func(context.Context) (bool, string, error) { return false, "", errors.New("read failed") }
		res, err := e.engine().Run(t.Context(), spec)
		if !errors.Is(err, engine.ErrResultUnknown) || res.Status != model.StepUnknown || e.step(1).Status != model.StepUnknown {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
}

// Resume: a process cut after the call finds the INTENT, Resolve reads AWS.
func TestResolveClosesAPendingStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		applied bool
		want    model.StepStatus
	}{{"applied", true, model.StepConfirmed}, {"not applied", false, model.StepFailed}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			e.lease.guardErr = store.ErrLeaseTooShort // leaves step 1 in INTENT
			if _, err := e.engine().Run(t.Context(), e.spec(256)); err == nil {
				t.Fatal("want the guard error")
			}
			e.lease.guardErr = nil
			if tc.applied {
				e.setMemory(256)(t.Context()) //nolint:errcheck // the change AWS applied before the cut
			}
			en := e.engine() // a new process reads the ledger
			res, err := en.Resolve(t.Context(), engine.ResolveSpec{Function: fnName, Verify: e.memoryIs(256)})
			if tc.applied != (err == nil) || res.Status != tc.want {
				t.Fatalf("res=%+v err=%v", res, err)
			}
			if !tc.applied && !errors.Is(err, engine.ErrNotApplied) {
				t.Fatalf("err = %v", err)
			}
			if e.step(1).Status != tc.want {
				t.Fatalf("step = %+v", e.step(1))
			}
			if _, err := en.Resolve(t.Context(), engine.ResolveSpec{Verify: e.memoryIs(256)}); !errors.Is(err, engine.ErrNothingToResolve) {
				t.Fatalf("second resolve = %v", err)
			}
		})
	}
}

func TestInvalidInput(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	if _, err := e.engine().Run(t.Context(), engine.Spec{}); !errors.Is(err, engine.ErrInvalidSpec) {
		t.Fatalf("empty spec = %v", err)
	}
	if _, err := engine.New(t.Context(), engine.Config{}); !errors.Is(err, engine.ErrInvalidSpec) {
		t.Fatalf("empty config = %v", err)
	}
	if _, err := e.engine().Resolve(t.Context(), engine.ResolveSpec{}); !errors.Is(err, engine.ErrInvalidSpec) {
		t.Fatalf("resolve without verify = %v", err)
	}
}

// Only FAILED is skipped by AfterFailed: INTENT and UNKNOWN keep blocking.
func TestAfterFailedSkipsOnlyFailed(t *testing.T) {
	t.Parallel()
	for _, status := range []model.StepStatus{model.StepIntent, model.StepUnknown} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			en := e.engine()
			if status == model.StepIntent {
				e.lease.guardErr = store.ErrLeaseTooShort
				_, _ = en.Run(t.Context(), e.spec(256))
				e.lease.guardErr = nil
			} else {
				e.lam.LoseResponse("UpdateFunctionConfiguration", 1)
				_, _ = en.Run(t.Context(), e.spec(256))
			}
			calls := e.lam.CallCount("UpdateFunctionConfiguration")
			next := e.spec(512)
			next.AfterFailed = true
			_, err := en.Run(t.Context(), next)
			var pe *engine.PreviousNotConfirmedError
			if !errors.As(err, &pe) || pe.Status != status {
				t.Fatalf("err = %v, want blocked by %s", err, status)
			}
			if e.lam.CallCount("UpdateFunctionConfiguration") != calls || len(e.steps()) != 1 {
				t.Fatal("a blocked step touched AWS or the ledger")
			}
		})
	}
}

// The SDK may retry inside: an earlier attempt applied the change and the next
// one got a conflict. Exhausted retries must not become a blind FAILED.
func appliedThenConflict(e *env, mem int32) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if _, err := e.setMemory(mem)(ctx); err != nil {
			return "", err
		}
		return "", &lambdatypes.ResourceConflictException{Message: aws.String("An update is in progress")}
	}
}

func TestExhaustedRetriesVerifyBeforeClosingFailed(t *testing.T) {
	t.Parallel()
	pol := engine.Policy{MaxAttempts: 2, Rand: func() float64 { return 0 }}
	t.Run("applied is CONFIRMED", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		spec := e.spec(256)
		spec.Call, spec.Verify = appliedThenConflict(e, 256), e.memoryIs(256)
		res, err := e.engineWith(pol).Run(t.Context(), spec)
		if err != nil || res.Status != model.StepConfirmed || !res.AlreadyApplied || e.step(1).Status != model.StepConfirmed {
			t.Fatalf("res=%+v err=%v step=%+v", res, err, e.step(1))
		}
	})
	t.Run("not applied is FAILED", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		for range 2 {
			e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.ResourceConflictException{})
		}
		spec := e.spec(256)
		spec.Verify = e.memoryIs(256)
		res, err := e.engineWith(pol).Run(t.Context(), spec)
		if !errors.Is(err, engine.ErrNotApplied) || !errors.Is(err, engine.ErrRetriesExhausted) || res.Status != model.StepFailed {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
	t.Run("the read fails: never FAILED blind", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		spec := e.spec(256)
		spec.Call = appliedThenConflict(e, 256)
		spec.Verify = func(context.Context) (bool, string, error) { return false, "", errors.New("read failed") }
		res, err := e.engineWith(pol).Run(t.Context(), spec)
		if err == nil || res.Status != model.StepIntent || e.step(1).Status != model.StepIntent {
			t.Fatalf("res=%+v err=%v step=%+v", res, err, e.step(1))
		}
	})
	t.Run("without verify the premise holds: FAILED", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		spec := e.spec(256)
		spec.Call = appliedThenConflict(e, 256)
		res, err := e.engineWith(pol).Run(t.Context(), spec)
		if !errors.Is(err, engine.ErrRetriesExhausted) || res.Status != model.StepFailed {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
}

// 412: the RevisionId is stale; the same call cannot succeed, so no retry.
func TestPreconditionFailedIsNotRetried(t *testing.T) {
	t.Parallel()
	for _, withVerify := range []bool{false, true} {
		e := newEnv(t, nil)
		e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.PreconditionFailedException{Message: aws.String("revision")})
		spec := e.spec(256)
		if withVerify {
			spec.Verify = e.memoryIs(256)
		}
		res, err := e.engine().Run(t.Context(), spec)
		if err == nil || res.Status != model.StepFailed || e.lam.CallCount("UpdateFunctionConfiguration") != 1 || len(e.clock.Sleeps) != 0 {
			t.Fatalf("verify=%v res=%+v err=%v calls=%d sleeps=%v", withVerify, res, err, e.lam.CallCount("UpdateFunctionConfiguration"), e.clock.Sleeps)
		}
		if withVerify && !errors.Is(err, engine.ErrNotApplied) {
			t.Fatalf("err = %v", err)
		}
	}
}
