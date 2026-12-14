package recover

// Rollback and the adoption observation under throttling: the first N calls of every Lambda operation answer
// 429 (N = 3 and 11) and the outcome is the one of the fault-free run. The clients are the production
// decorator, ratelimit.Wrap, in front of the fake.

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

var throttledOps = []string{
	"GetFunction", "GetAlias", "ListVersionsByFunction", "GetFunctionConcurrency", "GetProvisionedConcurrencyConfig",
	"GetFunctionEventInvokeConfig", "ListTags", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion",
	"UpdateAlias", "CreateAlias", "PutFunctionConcurrency", "DeleteFunctionConcurrency", "Invoke",
}

func throttleFirst(l *fakes.Lambda, n int) {
	for _, op := range throttledOps {
		for range n {
			l.RejectNext(op, &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), Type: aws.String("User"), Reason: lambdatypes.ThrottleReasonCallerRateLimitExceeded})
		}
	}
}

// virtClock is a clock whose Sleep advances it and returns: the waits of the retries cost nothing.
type virtClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *virtClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *virtClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	return nil
}

type throttleFull struct {
	awsapi.Lambda
	awsapi.LambdaAliasLister
	awsapi.LambdaPermissions
	awsapi.LambdaInvoker
	ratelimit.TriggerAPI
}

// trigList answers the trigger listing from the lister of the fixture.
type trigList struct {
	ratelimit.TriggerAPI
	l awsapi.LambdaTriggerLister
}

func (t trigList) ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, o ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return t.l.ListEventSourceMappings(ctx, in, o...)
}

func retrying(t *testing.T, inner awsapi.Lambda, lister *rbListers, inv awsapi.LambdaInvoker) *ratelimit.Client {
	t.Helper()
	clk := &virtClock{t: time.Unix(1_700_000_000, 0)}
	cfg := ratelimit.DefaultConfig()
	cfg.Clock = clk
	lim, err := ratelimit.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return ratelimit.Wrap(lim, throttleFull{Lambda: inner, LambdaAliasLister: lister, LambdaInvoker: inv, TriggerAPI: trigList{l: lister}}, ratelimit.WithReadPolicy(ratelimit.ReadPolicy{Clock: clk}))
}

// Rollback of a blocked deploy restores every alias and closes ROLLED_BACK under the same throttling.
func TestRollbackUnderThrottlingRestoresEveryAlias(t *testing.T) {
	for _, n := range []int{3, 11} {
		t.Run(fmt.Sprintf("first %d calls of each operation", n), func(t *testing.T) {
			f := blockedDeploy(t)
			w := retrying(t, f.lam, f.lst, f.lam)
			throttleFirst(f.lam, n)
			d := f.deps()
			d.Clients.Lambda, d.Clients.Reader, d.Clients.Invoker, d.Clients.Aliases, d.Clients.Lifecycle = w, w, w, w, w
			res, err := Rollback(t.Context(), d, f.input("exec-2"))
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			f.requireClosed(t, res)
			for _, k := range []string{"a", "b"} {
				if v := f.aliasVersion(k); v != "1" {
					t.Fatalf("alias of %s serves %s, want the baseline version 1", k, v)
				}
			}
			if f.lam.CallCount("GetAlias") <= n {
				t.Fatalf("the faults were not exercised (%d GetAlias calls)", f.lam.CallCount("GetAlias"))
			}
		})
	}
}

// The observation `adopt` and `deploy --adopt-drift` take of AWS is the same snapshot under throttling.
func TestAdoptObservationUnderThrottlingIsTheSameSnapshot(t *testing.T) {
	ref := newRBFx(t, "a", "b")
	targets := []observe.Target{{Key: "a", Name: rbName("a")}, {Key: "b", Name: rbName("b")}}
	want, err := observe.Observe(t.Context(), ref.lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{3, 11} {
		f := newRBFx(t, "a", "b")
		throttleFirst(f.lam, n)
		w := retrying(t, f.lam, f.lst, f.lam)
		got, err := observe.Observe(t.Context(), w, "live", targets)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if !reflect.DeepEqual(got.Functions, want.Functions) {
			t.Fatalf("n=%d: the snapshot under throttling differs:\n%+v\nwant\n%+v", n, got.Functions, want.Functions)
		}
	}
}

// `status` says why a lane failed: the cause the run recorded in the FUNCTION row, in the text and in JSON.
func TestStatusShowsTheFailureCauseOfEachLane(t *testing.T) {
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	e.put(statusTestState(pk, model.AvailabilityBlocked, "op-1"), statusTestOp(pk, "op-1", model.OpBlocked))
	for key, cause := range map[string]string{"f01": "throttle: reading alias: TooManyRequestsException: Rate exceeded", "f02": ""} {
		row := model.FunctionRow{Key: model.Key{PK: pk, SK: model.FunctionSK("op-1", key)}, FailureCause: cause}
		if err := e.st.Do(t.Context(), store.Create(row)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.LaneFailures) != 1 || got.LaneFailures[0].Function != "f01" || !strings.Contains(got.LaneFailures[0].Cause, "throttle") {
		t.Fatalf("LaneFailures = %+v, want only f01 with its throttle", got.LaneFailures)
	}
	var out bytes.Buffer
	if err := got.WriteText(&out, statusTestNow); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "lane failure f01: throttle") {
		t.Fatalf("text lacks the lane failure:\n%s", out.String())
	}
}
