package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// A Run that is already waiting for the INTENT turn when the stop is set gives way to it: no row, no call. The stop is set
// after the Run passed the first check and before it got the turn (another lane holds the numbering).
func TestStopSetWhileRunWaitsForTheIntentTurnWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	stop := engine.NewStopper()
	en, err := engine.New(t.Context(), engine.Config{PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock, Stopper: stop})
	if err != nil {
		t.Fatal(err)
	}
	_, _, release := en.Reserve(t.Context()) // another lane holds the numbering
	called := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := en.Run(t.Context(), laneSpec(laneFn(1), model.StepUpdateCode, func(context.Context) (string, error) { called <- struct{}{}; return "", nil }))
		done <- err
	}()
	time.Sleep(100 * time.Millisecond) // the Run is parked on the turn
	stop.Set(errors.New("another lane failed"))
	release()
	if err := <-done; !errors.Is(err, engine.ErrStopped) {
		t.Fatalf("Run: %v, want ErrStopped", err)
	}
	if len(called) != 0 || len(e.steps()) != 0 {
		t.Fatalf("the Run that waited for its turn called AWS (%d) or wrote rows (%d)", len(called), len(e.steps()))
	}
}

// The waiting budget of the AWS call chain bounds the retries of AWS calls only: a DynamoDB write under a spent budget is
// still sent again, up to its attempts.
func TestWriteRetriesAreNotCutByTheAWSWaitBudget(t *testing.T) {
	t.Parallel()
	clk := newClock()
	ctx := ratelimit.WithBudget(t.Context(), time.Nanosecond)
	if ratelimit.BudgetFrom(ctx).Take(time.Hour) {
		t.Fatal("setup: the budget must be spent")
	}
	calls := 0
	err := engine.Policy{Rand: func() float64 { return 0 }}.RunWrite(ctx, clk, func() error {
		calls++
		if calls < 3 {
			return &smithy.GenericAPIError{Code: "ProvisionedThroughputExceededException", Message: "slow down", Fault: smithy.FaultClient}
		}
		return nil
	}, nil)
	if err != nil || calls != 3 {
		t.Fatalf("err = %v after %d calls, want success on the third", err, calls)
	}
}

// A Retry-After longer than a minute is honored up to a minute: a bogus hour from AWS never parks a worker for an hour.
func TestRetryAfterIsBoundedToAMinute(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.lam.RejectNext("UpdateFunctionConfiguration", &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String("3600")})
	res, err := e.engineWith(engine.Policy{Rand: func() float64 { return 0 }}).Run(t.Context(), e.spec(256))
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("err = %v res = %+v", err, res)
	}
	if len(e.clock.Sleeps) != 1 || e.clock.Sleeps[0] != time.Minute {
		t.Fatalf("sleeps = %v, want the Retry-After capped at one minute", e.clock.Sleeps)
	}
}
