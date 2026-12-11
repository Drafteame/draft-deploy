package observe_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// latLambda answers every read after a fixed latency, like Lambda does from a CI runner.
type latLambda struct {
	ratelimit.ReadAPI
	lat time.Duration
}

func (l latLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	time.Sleep(l.lat)
	return &lambda.GetFunctionOutput{Configuration: &types.FunctionConfiguration{
		FunctionName: in.FunctionName, RevisionId: aws.String("r"), CodeSha256: aws.String("sha"),
		MemorySize: aws.Int32(128), Timeout: aws.Int32(10), State: types.StateActive,
		LastUpdateStatus: types.LastUpdateStatusSuccessful, Version: aws.String("3"),
	}}, nil
}

func (l latLambda) GetAlias(_ context.Context, in *lambda.GetAliasInput, _ ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	time.Sleep(l.lat)
	return &lambda.GetAliasOutput{Name: in.Name, FunctionVersion: aws.String("3"), RevisionId: aws.String("a")}, nil
}

func (l latLambda) ListVersionsByFunction(_ context.Context, _ *lambda.ListVersionsByFunctionInput, _ ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	time.Sleep(l.lat)
	return &lambda.ListVersionsByFunctionOutput{Versions: []types.FunctionConfiguration{{Version: aws.String("3")}}}, nil
}

func (l latLambda) GetProvisionedConcurrencyConfig(context.Context, *lambda.GetProvisionedConcurrencyConfigInput, ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	time.Sleep(l.lat)
	return nil, &types.ProvisionedConcurrencyConfigNotFoundException{}
}

func (l latLambda) GetFunctionEventInvokeConfig(context.Context, *lambda.GetFunctionEventInvokeConfigInput, ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	time.Sleep(l.lat)
	return &lambda.GetFunctionEventInvokeConfigOutput{}, nil
}

func stat(d []time.Duration) (med, p90 time.Duration) {
	slices.Sort(d)
	return d[len(d)/2], d[(len(d)*9+9)/10-1]
}

// TestBenchObserve70 measures the observe of prepare for 70 functions. Run with BENCH_PREPARE=1.
func TestBenchObserve70(t *testing.T) {
	if os.Getenv("BENCH_PREPARE") == "" {
		t.Skip("BENCH_PREPARE not set")
	}
	targets := make([]observe.Target, 70)
	for i := range targets {
		targets[i] = observe.Target{Key: fmt.Sprintf("fn%02d", i), Name: fmt.Sprintf("svc-dev-fn%02d", i)}
	}
	const n = 5
	run := func(label string, workers, parallelDeploys int, limited bool) {
		var ds []time.Duration
		for range n {
			var rd = ratelimit.ReadAPI(latLambda{lat: 80 * time.Millisecond})
			var l *ratelimit.Limiter
			if limited {
				var err error
				if l, err = ratelimit.New(ratelimit.ForParallelDeploys(parallelDeploys)); err != nil {
					t.Fatal(err)
				}
				rd = ratelimit.WrapReads(l, rd, ratelimit.ReadPolicy{})
			}
			start := time.Now()
			if _, err := observe.ObserveWith(context.Background(), rd, "live", targets, workers); err != nil {
				t.Fatal(err)
			}
			ds = append(ds, time.Since(start))
		}
		med, p90 := stat(ds)
		t.Logf("%-46s median=%6.1fs p90=%6.1fs", label, med.Seconds(), p90.Seconds())
	}
	run("no limiter, 4 workers", 4, 1, false)
	run("no limiter, 10 workers", 10, 1, false)
	run("limiter dev (parallel=1), 4 workers", 4, 1, true)
	run("limiter dev (parallel=1), 10 workers", 10, 1, true)
	run("limiter (parallel=30 floor), 10 workers", 10, 30, true)
}
