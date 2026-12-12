package deploy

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

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

type benchLambda struct {
	ratelimit.Full
	lat time.Duration
}

func (l benchLambda) GetFunction(_ context.Context, in *lambda.GetFunctionInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	time.Sleep(l.lat)
	return &lambda.GetFunctionOutput{Configuration: &types.FunctionConfiguration{FunctionName: in.FunctionName, Role: aws.String("arn:role")}}, nil
}

func (l benchLambda) GetAlias(_ context.Context, in *lambda.GetAliasInput, _ ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	time.Sleep(l.lat)
	return &lambda.GetAliasOutput{Name: in.Name, FunctionVersion: aws.String("3")}, nil
}

// TestBenchReadRoles measures the preflight read of 70 functions (86 ms per call, the limiter of a dev release) with
// the pool of the preflight: 1 worker is the loop it replaced. BENCH_PREPARE=1 enables it.
func TestBenchReadRoles(t *testing.T) {
	if os.Getenv("BENCH_PREPARE") == "" {
		t.Skip("BENCH_PREPARE not set")
	}
	fns := make([]config.ResolvedFunction, 70)
	for i := range fns {
		fns[i] = config.ResolvedFunction{AWSName: fmt.Sprintf("svc-dev-fn%02d", i), Alias: "live"}
	}
	for _, w := range []int{1, preflightWorkers} {
		var ds []time.Duration
		for range 5 {
			lim, err := ratelimit.New(ratelimit.ForParallelDeploys(1))
			if err != nil {
				t.Fatal(err)
			}
			d := deployer.NewWithLambda(aws.Config{}, ratelimit.Wrap(lim, benchLambda{lat: 86 * time.Millisecond}))
			start := time.Now()
			for _, r := range readRoles(t.Context(), d, fns, w) {
				if r.err != nil {
					t.Fatal(r.err)
				}
			}
			ds = append(ds, time.Since(start))
		}
		slices.Sort(ds)
		t.Logf("readRoles 70 fns, %d workers: median=%.2fs p90=%.2fs (n=5)", w, ds[2].Seconds(), ds[4].Seconds())
	}
}
