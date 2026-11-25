package telemetry_test

import (
	"context"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// A step with a retry, instrumented the way every step is. Without a provider
// this does nothing at all.
func Example() {
	ctx := context.Background()
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy, Service: "svc", Stage: "dev", OpID: "op-1"}, "")
	defer endRun(nil)

	stepCtx, endStep := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateCode, Function: "api"})
	telemetry.Event(stepCtx, telemetry.EventRetry, telemetry.Attempt(1), telemetry.BackoffMS(200))
	telemetry.Annotate(stepCtx,
		telemetry.StepResult{Status: model.StepConfirmed, Attempts: 2, RetryCount: 1, RetryBackoffMS: 200},
		telemetry.LambdaCodeSizeBytes(1024),
	)
	endStep(nil)
	_, _ = fmt.Println("done")
	// Output: done
}

// ClassifyError maps AWS errors to the closed set of error.class values.
func ExampleClassifyError() {
	_, _ = fmt.Println(telemetry.ClassifyError(context.Canceled))
	// Output: canceled
}

func examplePrune(ctx context.Context) (err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanPrune)
	defer telemetry.EndWith(end, &err)()
	telemetry.Annotate(ctx, telemetry.PruneInfo{Deleted: 3})
	return nil
}

// The recommended pattern: a named return and EndWith.
func ExampleEndWith() {
	_, _ = fmt.Println(examplePrune(context.Background()))
	// Output: <nil>
}
