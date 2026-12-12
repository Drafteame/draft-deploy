package run

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// benchLam adds a fixed latency to every Lambda call and records when each one went out.
type benchLam struct {
	awsapi.Lambda
	lat time.Duration
	log *benchLog
}

type benchCall struct {
	op string
	at time.Time
}

type benchLog struct {
	mu    sync.Mutex
	calls []benchCall
}

func (b benchLam) tick(op string) {
	b.log.mu.Lock()
	b.log.calls = append(b.log.calls, benchCall{op, time.Now()})
	b.log.mu.Unlock()
	time.Sleep(b.lat)
}

func (b benchLam) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	b.tick("GetFunction")
	return b.Lambda.GetFunction(ctx, in, o...)
}

func (b benchLam) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	b.tick("GetAlias")
	return b.Lambda.GetAlias(ctx, in, o...)
}

func (b benchLam) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	b.tick("ListVersionsByFunction")
	return b.Lambda.ListVersionsByFunction(ctx, in, o...)
}

func (b benchLam) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	b.tick("GetFunctionConcurrency")
	return b.Lambda.GetFunctionConcurrency(ctx, in, o...)
}

func (b benchLam) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	b.tick("GetProvisionedConcurrencyConfig")
	return b.Lambda.GetProvisionedConcurrencyConfig(ctx, in, o...)
}

func (b benchLam) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	b.tick("GetFunctionEventInvokeConfig")
	return b.Lambda.GetFunctionEventInvokeConfig(ctx, in, o...)
}

func (b benchLam) ListTags(ctx context.Context, in *lambda.ListTagsInput, o ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	b.tick("ListTags")
	return b.Lambda.ListTags(ctx, in, o...)
}

func (b benchLam) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, o ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	b.tick("CreateFunction")
	return b.Lambda.CreateFunction(ctx, in, o...)
}

func (b benchLam) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	b.tick("DeleteFunction")
	return b.Lambda.DeleteFunction(ctx, in, o...)
}

func (b benchLam) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	b.tick("UpdateFunctionCode")
	return b.Lambda.UpdateFunctionCode(ctx, in, o...)
}

func (b benchLam) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	b.tick("UpdateFunctionConfiguration")
	return b.Lambda.UpdateFunctionConfiguration(ctx, in, o...)
}

func (b benchLam) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	b.tick("PublishVersion")
	return b.Lambda.PublishVersion(ctx, in, o...)
}

func (b benchLam) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, o ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	b.tick("CreateAlias")
	return b.Lambda.CreateAlias(ctx, in, o...)
}

func (b benchLam) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	b.tick("UpdateAlias")
	return b.Lambda.UpdateAlias(ctx, in, o...)
}

func (b benchLam) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	b.tick("PutFunctionConcurrency")
	return b.Lambda.PutFunctionConcurrency(ctx, in, o...)
}

func (b benchLam) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	b.tick("DeleteFunctionConcurrency")
	return b.Lambda.DeleteFunctionConcurrency(ctx, in, o...)
}

func (b benchLam) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	b.tick("PutProvisionedConcurrencyConfig")
	return b.Lambda.PutProvisionedConcurrencyConfig(ctx, in, o...)
}

func (b benchLam) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	b.tick("DeleteProvisionedConcurrencyConfig")
	return b.Lambda.DeleteProvisionedConcurrencyConfig(ctx, in, o...)
}

func (b benchLam) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	b.tick("PutFunctionEventInvokeConfig")
	return b.Lambda.PutFunctionEventInvokeConfig(ctx, in, o...)
}

func (b benchLam) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	b.tick("DeleteFunctionEventInvokeConfig")
	return b.Lambda.DeleteFunctionEventInvokeConfig(ctx, in, o...)
}

func (b benchLam) TagResource(ctx context.Context, in *lambda.TagResourceInput, o ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	b.tick("TagResource")
	return b.Lambda.TagResource(ctx, in, o...)
}

func (b benchLam) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, o ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	b.tick("UntagResource")
	return b.Lambda.UntagResource(ctx, in, o...)
}

// TestBenchPhases70 runs a whole direct deploy of 70 changed functions against fakes with 80 ms of latency and
// the real limiter of a dev release (parallel deploys 1), and splits the wall clock and the Lambda calls per phase and
// sub-step. BENCH_PREPARE=1 enables it; BENCH_N is the number of runs (default 1).
func TestBenchPhases70(t *testing.T) {
	if os.Getenv("BENCH_PREPARE") == "" {
		t.Skip("BENCH_PREPARE not set")
	}
	n, _ := strconv.Atoi(os.Getenv("BENCH_N"))
	n = max(n, 1)
	_ = []string{
		telemetry.SpanPrepare.String(), telemetry.SpanLeaseAcquire.String(), telemetry.SpanObserve.String(), telemetry.SpanPlan.String(),
		telemetry.SpanBaselineGet.String(), telemetry.SpanBaselinePut.String(),
		telemetry.SpanPublish.String(), telemetry.SpanTrafficSwap.String(), telemetry.SpanFinalize.String(),
	}
	for range n {
		t.Run("run", func(t *testing.T) {
			e := newEnv(t)
			e.realSHA = true
			var fns []pkgFn
			for i := range 70 {
				k := fmt.Sprintf("f%02d", i)
				e.serverlessFn(k, "code-"+k)
			}
			e.seedService()
			for i := range 70 {
				k := fmt.Sprintf("f%02d", i)
				fns = append(fns, pkgFn{key: k, code: "code2-" + k})
			}
			in := e.execInput(e.uploadPkg(i64(1), fns...), "x1")
			in.Concurrency = DefaultConcurrency
			in.Rollout.Steps = []int{100}
			lim, err := ratelimit.New(ratelimit.ForParallelDeploys(1))
			if err != nil {
				t.Fatal(err)
			}
			log := &benchLog{}
			d := profileDepsWrapped(e, func(l awsapi.Lambda) awsapi.Lambda {
				return ratelimit.WrapLambda(lim, benchLam{Lambda: l, lat: 80 * time.Millisecond, log: log})
			})
			rec, ctx := telemetrytest.NewRecorder(t)
			s, err := Run(ctx, d, in)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			t.Cleanup(func() { s.Finish(nil) })
			if res, err := s.Execute(); err != nil || res.Status != "SUCCEEDED" {
				t.Fatalf("deploy: %v %+v", err, res)
			}
			spans := rec.Spans()
			var t0 time.Time
			for _, sp := range spans {
				if t0.IsZero() || sp.Start.Before(t0) {
					t0 = sp.Start
				}
			}
			sort.Slice(spans, func(a, b int) bool { return spans[a].Start.Before(spans[b].Start) })
			log.mu.Lock()
			defer log.mu.Unlock()
			total := map[string]int{}
			for _, c := range log.calls {
				total[c.op]++
			}
			t.Logf("TOTAL calls %v", total)
			type grp struct {
				n      int
				lo, hi time.Time
				calls  map[string]int
			}
			groups := map[string]*grp{}
			var order []string
			for _, sp := range spans {
				if sp.Name == "test.root" || sp.Name == "recovery.observe.function" {
					continue
				}
				key := sp.Name
				for k, v := range sp.Attrs {
					if k == "step.kind" || k == "recovery.step.kind" || k == "step.type" {
						key += ":" + v.AsString()
					}
				}
				g := groups[key]
				if g == nil {
					g = &grp{lo: sp.Start, calls: map[string]int{}}
					groups[key] = g
					order = append(order, key)
				}
				g.n++
				if sp.Start.Before(g.lo) {
					g.lo = sp.Start
				}
				if sp.End.After(g.hi) {
					g.hi = sp.End
				}
			}
			for _, call := range log.calls {
				for _, key := range order {
					g := groups[key]
					if !call.at.Before(g.lo) && !call.at.After(g.hi) && g.n > 0 {
						g.calls[call.op]++
					}
				}
			}
			for _, key := range order {
				g := groups[key]
				t.Logf("GROUP %-44s n=%3d start=%6.1fs end=%6.1fs span=%6.1fs calls(in window)=%v", key, g.n, g.lo.Sub(t0).Seconds(), g.hi.Sub(t0).Seconds(), g.hi.Sub(g.lo).Seconds(), g.calls)
			}
		})
	}
}
