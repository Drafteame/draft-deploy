//go:build faultinject

package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// installCut cuts at step 1 and the phase. The hook is global: these tests are
// not parallel and restore it before returning (parallel tests only start after
// every serial test of the package has finished).
func installCut(t *testing.T, phase fault.Phase) (restore func()) {
	t.Helper()
	h, err := faults.NewCutHook("1:"+string(phase), nil)
	if err != nil {
		t.Fatal(err)
	}
	restore = faults.Install(h)
	t.Cleanup(restore)
	return restore
}

// Cutting at each of the four phases leaves the step recorded as the SPEC says,
// and a new process resolves it against AWS before going on.
func TestCutAtEachPhaseLeavesTheStepRecorded(t *testing.T) {
	for _, tc := range []struct {
		phase       fault.Phase
		wantRows    int
		wantStatus  model.StepStatus
		wantMemory  int32 // what AWS holds after the cut
		wantResolve model.StepStatus
	}{
		{fault.BeforeIntent, 0, "", 128, ""},
		{fault.AfterIntent, 1, model.StepIntent, 128, model.StepFailed},
		{fault.AfterCall, 1, model.StepIntent, 256, model.StepConfirmed},
		{fault.BeforeConfirm, 1, model.StepIntent, 256, model.StepConfirmed},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			e := newEnv(t, nil)
			rec, ctx := telemetrytest.NewRecorder(t)
			restore := installCut(t, tc.phase)
			_, err := e.engine().Run(ctx, e.spec(256))
			if !errors.Is(err, faults.ErrCut) {
				t.Fatalf("err = %v, want the cut", err)
			}
			rows := e.steps()
			if len(rows) != tc.wantRows || (tc.wantRows == 1 && rows[0].Status != tc.wantStatus) {
				t.Fatalf("ledger = %+v, want %d row(s) %s", rows, tc.wantRows, tc.wantStatus)
			}
			if e.memory() != tc.wantMemory {
				t.Fatalf("AWS memory = %d, want %d", e.memory(), tc.wantMemory)
			}
			if tc.phase == fault.BeforeIntent && e.lam.CallCount("UpdateFunctionConfiguration") != 0 {
				t.Fatal("AWS was called before the intent")
			}
			rec.One(t, telemetry.SpanStep) // the span of the cut step ended (the recorder checks it at cleanup)
			if tc.phase != fault.BeforeIntent {
				rec.One(t, telemetry.SpanStep).RequireAttr(t, "step.status", "INTENT")
			}

			// A new process (the hook is gone: the old one died).
			restore()
			fresh := e.engine()
			if tc.wantRows == 0 {
				if _, err := fresh.Run(t.Context(), e.spec(256)); err != nil {
					t.Fatalf("nothing was recorded, so the step runs: %v", err)
				}
				return
			}
			if _, err := fresh.Run(t.Context(), e.spec(512)); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
				t.Fatalf("next step = %v, want it blocked by the INTENT", err)
			}
			res, rerr := fresh.Resolve(t.Context(), engine.ResolveSpec{Function: fnName, Verify: e.memoryIs(256)})
			if res.Status != tc.wantResolve || (tc.wantResolve == model.StepConfirmed) != (rerr == nil) {
				t.Fatalf("resolve = %+v, %v; want %s", res, rerr, tc.wantResolve)
			}
			// After CONFIRMED the operation goes on; after FAILED the decision is a new step.
			next := e.spec(512)
			next.AfterFailed = tc.wantResolve == model.StepFailed
			if _, err := fresh.Run(t.Context(), next); err != nil {
				t.Fatalf("step after the resolution: %v", err)
			}
		})
	}
}

func lambdaCall(client awsapi.Lambda, mem int32) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		_, err := client.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{
			FunctionName: aws.String(fnName), MemorySize: aws.Int32(mem),
		})
		return "", err
	}
}

// B2's LostResponse applies the call and returns an ambiguous timeout.
func TestInjectedLostResponseLeavesUnknownAndVerifyConfirms(t *testing.T) {
	t.Parallel()
	for _, withVerify := range []bool{false, true} {
		name := "without verify"
		if withVerify {
			name = "with verify"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			rec, ctx := telemetrytest.NewRecorder(t)
			inj := faults.NewInjector(faults.Rule{Op: "UpdateFunctionConfiguration", Call: 1, Kind: faults.LostResponse})
			spec := e.spec(256)
			spec.Call = lambdaCall(faults.WrapLambda(inj, e.lam), 256)
			if withVerify {
				spec.Verify = e.memoryIs(256)
			}
			_, err := e.engine().Run(ctx, spec)
			step := rec.One(t, telemetry.SpanStep)
			if withVerify {
				if err != nil {
					t.Fatal(err)
				}
				step.RequireAttr(t, "step.status", "CONFIRMED")
				step.RequireAttr(t, "step.already_applied", true)
			} else {
				if !errors.Is(err, engine.ErrResultUnknown) || !errors.Is(err, faults.ErrLostResponse) {
					t.Fatalf("err = %v", err)
				}
				step.RequireError(t, telemetry.ClassLostResponse)
				step.RequireAttr(t, "step.status", "UNKNOWN")
				if e.step(1).Status != model.StepUnknown {
					t.Fatalf("step = %+v", e.step(1))
				}
			}
			if e.memory() != 256 {
				t.Fatal("the lost response had been applied")
			}
		})
	}
}

func TestInjectedAWSThrottlingIsRetriedWithBackoff(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	rec, ctx := telemetrytest.NewRecorder(t)
	inj := faults.NewInjector(faults.Rule{Op: "UpdateFunctionConfiguration", Call: 1, Times: 2, Kind: faults.Throttle})
	spec := e.spec(256)
	spec.Call = lambdaCall(faults.WrapLambda(inj, e.lam), 256)
	res, err := e.engineWith(engine.Policy{Base: time.Second, Rand: func() float64 { return 0 }}).Run(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if res.RetryCount != 2 || res.ThrottledCount != 2 || len(e.clock.Sleeps) != 2 || e.clock.Sleeps[0] != 500*time.Millisecond || e.clock.Sleeps[1] != time.Second {
		t.Fatalf("res=%+v sleeps=%v", res, e.clock.Sleeps)
	}
	step := rec.One(t, telemetry.SpanStep)
	step.RequireAttr(t, "step.throttled.count", 2)
	step.RequireAttr(t, "step.retry.count", 2)
}

// DynamoDB side: a lost response on the INTENT is resolved by the store's
// own-write rule; the retry does not create a second step.
func TestInjectedLostResponseOnTheIntentWrite(t *testing.T) {
	t.Parallel()
	var inj *faults.Injector
	e := newEnv(t, func(db awsapi.DynamoDB) awsapi.DynamoDB {
		inj = faults.NewInjector()
		return faults.WrapDynamoDB(inj, db)
	})
	inj.Add(faults.Rule{Op: "TransactWriteItems", Call: 1, Kind: faults.LostResponse})
	rec, ctx := telemetrytest.NewRecorder(t)
	res, err := e.engine().Run(ctx, e.spec(256))
	if err != nil {
		t.Fatal(err)
	}
	if rows := e.steps(); len(rows) != 1 || rows[0].Status != model.StepConfirmed || res.RetryCount != 1 {
		t.Fatalf("rows=%+v res=%+v", rows, res)
	}
	intent := child(t, rec, rec.One(t, telemetry.SpanStep), telemetry.SpanStepIntent)
	intent.RequireAttr(t, "db.transaction.items", 2)
	if intent.StatusCode != 0 {
		t.Fatalf("the intent phase must end OK after the retry: %v", intent.StatusCode)
	}
	if e.memory() != 256 {
		t.Fatal("AWS not changed")
	}
}

// DynamoDB side, before the call: the INTENT cannot be written. The error says it is the INTENT (no AWS call was
// made for the step) and the step has no row.
func TestInjectedDynamoDBDownOnTheIntentIsAnIntentWriteError(t *testing.T) {
	t.Parallel()
	var inj *faults.Injector
	e := newEnv(t, func(db awsapi.DynamoDB) awsapi.DynamoDB {
		inj = faults.NewInjector()
		return faults.WrapDynamoDB(inj, db)
	})
	inj.Add(faults.Rule{Op: "TransactWriteItems", Call: 1, Times: 3, Kind: faults.Throttle})
	_, err := e.engineWith(engine.Policy{MaxAttempts: 3, Rand: func() float64 { return 0 }}).Run(t.Context(), e.spec(256))
	we := new(engine.WriteError)
	if !errors.Is(err, engine.ErrWriteRetriesExhausted) || !errors.As(err, &we) || !we.Intent || we.Seq != 1 {
		t.Fatalf("err = %v, want the WriteError of the INTENT of step 1", err)
	}
	if len(e.steps()) != 0 || e.memory() == 256 {
		t.Fatalf("steps = %+v memory = %d: nothing may be written or sent", e.steps(), e.memory())
	}
}

// DynamoDB side: AWS applied the change but CONFIRMED cannot be written. The step
// stays INTENT and the engine does not advance (SPEC chaos table).
func TestInjectedDynamoDBDownAfterTheCallLeavesIntentAndDoesNotAdvance(t *testing.T) {
	t.Parallel()
	var inj *faults.Injector
	e := newEnv(t, func(db awsapi.DynamoDB) awsapi.DynamoDB {
		inj = faults.NewInjector()
		return faults.WrapDynamoDB(inj, db)
	})
	inj.Add(faults.Rule{Op: "TransactWriteItems", Call: 2, Times: 3, Kind: faults.Throttle}) // call 1 is the INTENT; calls 2-4 are the three attempts
	rec, ctx := telemetrytest.NewRecorder(t)
	en := e.engineWith(engine.Policy{MaxAttempts: 3, Rand: func() float64 { return 0 }})
	_, err := en.Run(ctx, e.spec(256))
	if !errors.Is(err, engine.ErrWriteRetriesExhausted) || telemetry.ClassifyError(err) != telemetry.ClassThrottle {
		t.Fatalf("err = %v", err)
	}
	// The failed write is the close of the step, after the AWS call: the block reason depends on it.
	if we := new(engine.WriteError); !errors.As(err, &we) || we.Intent || we.Seq != 1 {
		t.Fatalf("err = %v, want the WriteError of the close of step 1", err)
	}
	if e.memory() != 256 || e.step(1).Status != model.StepIntent {
		t.Fatalf("memory=%d step=%+v: the function has the change and the ledger says INTENT", e.memory(), e.step(1))
	}
	confirm := child(t, rec, rec.One(t, telemetry.SpanStep), telemetry.SpanStepConfirm)
	confirm.RequireError(t, telemetry.ClassThrottle)
	if _, err := en.Run(t.Context(), e.spec(512)); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
		t.Fatalf("next step = %v, want it blocked", err)
	}
	if e.memory() != 256 || len(e.steps()) != 1 {
		t.Fatal("the blocked step reached AWS or the ledger")
	}
	// DynamoDB is back: resume asks AWS, sees the change and confirms.
	res, err := e.engine().Resolve(t.Context(), engine.ResolveSpec{Verify: e.memoryIs(256)})
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("resolve = %+v, %v", res, err)
	}
}

// DynamoDB throttling is only in step.retry.count: step.throttled.count and the
// throttled event are for AWS (Lambda) throttling.
func TestDynamoDBThrottleDoesNotCountAsAWSThrottle(t *testing.T) {
	t.Parallel()
	var inj *faults.Injector
	e := newEnv(t, func(db awsapi.DynamoDB) awsapi.DynamoDB {
		inj = faults.NewInjector()
		return faults.WrapDynamoDB(inj, db)
	})
	inj.Add(faults.Rule{Op: "TransactWriteItems", Call: 1, Times: 2, Kind: faults.Throttle})
	rec, ctx := telemetrytest.NewRecorder(t)
	res, err := e.engine().Run(ctx, e.spec(256))
	if err != nil || res.RetryCount != 2 || res.ThrottledCount != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	step := rec.One(t, telemetry.SpanStep)
	step.RequireAttr(t, "step.retry.count", 2)
	step.RequireAttr(t, "step.throttled.count", 0)
	if len(step.EventsNamed(telemetry.EventThrottled)) != 0 || len(step.EventsNamed(telemetry.EventRetry)) != 2 {
		t.Fatalf("events = %+v", step.Events)
	}
}
