package deploy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

var summaryCalls = regexp.MustCompile(`api=(\w+) calls=(\d+)`)

// callsByAPI is what the process Limiter has seen so far, per API operation, retired Limiters included.
func callsByAPI() map[string]int {
	out := map[string]int{}
	for _, line := range lambdaclient.Summary() {
		if m := summaryCalls.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[2])
			out[m[1]] = n
		}
	}
	return out
}

// restoreProcessLimiter puts the process Limiter back to a single deploy when the test is done.
func restoreProcessLimiter(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { _, _ = lambdaclient.LimiterFor(1) })
}

// The preflight of `deploy` reads through the process Limiter (30 processes each reading every function of the
// service would otherwise start unpaced), and that Limiter has the share of --parallel-deploys already: it is
// sized BEFORE the first read.
func TestPreflightReadsThroughTheLimiterSizedForTheRelease(t *testing.T) {
	restoreProcessLimiter(t)
	var deployed bool
	deps, opts := splitDeps(t, false, false, &deployed)
	opts.ParallelDeploys = 5
	// The rate the Limiter has when each preflight request is sent: it must be the release's share from the first one.
	var rates []float64
	load := deps.LoadAWSConfig
	deps.LoadAWSConfig = func(ctx context.Context, profile string) (awssdk.Config, error) {
		cfg, err := load(ctx, profile)
		inner := cfg.HTTPClient.(*http.Client).Transport
		cfg.HTTPClient = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			rates = append(rates, lambdaclient.ProcessLimiter().Rate(ratelimit.ClassControl))
			return inner.RoundTrip(r)
		})}
		return cfg, err
	}
	if _, err := lambdaclient.LimiterFor(1); err != nil { // what an earlier command of the process would have left
		t.Fatal(err)
	}
	before := callsByAPI()
	if err := ExecWith(t.Context(), opts, deps); err != nil {
		t.Fatal(err)
	}
	after := callsByAPI()
	for _, api := range []string{"GetFunction", "GetAlias"} {
		if after[api] <= before[api] {
			t.Errorf("the preflight made no %s call through the limiter (before %d, after %d)", api, before[api], after[api])
		}
	}
	if len(rates) == 0 || rates[0] != 3 { // 15 req/s / 5 deploys
		t.Fatalf("control rate at the first preflight request %v, want 3: the Limiter must be sized for 5 parallel deploys BEFORE the first read", rates)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The classic deploy ignores DRAFT_DEPLOY_PARALLEL_DEPLOYS (a CI shares the variable between steps): its
// Limiter is the one of a single deploy.
func TestClassicDeployDoesNotSizeTheLimiterFromTheEnvironment(t *testing.T) {
	restoreProcessLimiter(t)
	var deployed bool
	deps, opts := splitDeps(t, false, false, &deployed)
	deps.Recovery.Flags = recovery.Config{} // not enabled: no state table, no package bucket
	deps.Recovery.Getenv = func(k string) string {
		if k == ratelimit.ParallelDeploysEnv {
			return "12"
		}
		return ""
	}
	stop := errors.New("stop after the preflight")
	deps.BuildAppConfig = func(context.Context, string, string, string) error { return stop }
	if _, err := lambdaclient.LimiterFor(1); err != nil {
		t.Fatal(err)
	}
	if err := ExecWith(t.Context(), opts, deps); !errors.Is(err, stop) {
		t.Fatalf("err = %v, want the stop of the test (the preflight must have passed)", err)
	}
	if got := lambdaclient.ProcessLimiter().Rate(ratelimit.ClassControl); got != 10 {
		t.Fatalf("control rate %v, want 10 (one deploy)", got)
	}
}

func TestParallelDeploysFlagWinsEvenAtOne(t *testing.T) {
	r := &Recovery{Getenv: func(k string) string {
		if k == ratelimit.ParallelDeploysEnv {
			return "12"
		}
		return ""
	}}
	if got, err := r.parallelDeploys(recoveryRunWith(Options{ParallelDeploys: 1}, nil)); err != nil || got != 1 {
		t.Fatalf("--parallel-deploys 1 over the environment: %d %v", got, err)
	}
}

type countingLambda struct{ calls atomic.Int64 }

func (c *countingLambda) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"AliasArn":"a"}`)), Request: r}, nil
}

// productionClients puts the Limiter it is GIVEN (the one sized for the release) in front of the calls of the steps.
func TestProductionClientsUseTheLimiterTheyAreGiven(t *testing.T) {
	restoreProcessLimiter(t)
	lim, err := ratelimit.New(ratelimit.ForParallelDeploys(1))
	if err != nil {
		t.Fatal(err)
	}
	srv := &countingLambda{}
	cfg := awssdk.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""), HTTPClient: &http.Client{Transport: srv}}
	c := productionClients(cfg, "123456789012", lim)
	if _, err := c.Reader.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: awssdk.String("f"), Name: awssdk.String("a")}); err != nil {
		t.Fatal(err)
	}
	if got := lim.Stats().Control.Calls; got != 1 || srv.calls.Load() != 1 {
		t.Fatalf("the given Limiter saw %d calls for %d requests, want 1 and 1", got, srv.calls.Load())
	}
}

type iamThrottleOnce struct{ calls atomic.Int64 }

func (s *iamThrottleOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	body := `<CreateRoleResponse><CreateRoleResult><Role><RoleName>r</RoleName><Arn>arn:aws:iam::1:role/r</Arn></Role></CreateRoleResult></CreateRoleResponse>`
	code := 200
	if s.calls.Add(1) == 1 {
		code, body = 400, `<ErrorResponse><Error><Type>Sender</Type><Code>Throttling</Code><Message>Rate exceeded</Message></Error><RequestId>r</RequestId></ErrorResponse>`
	}
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// ENSURE_IAM's client makes ONE attempt for a write: the engine, not the SDK, owns the retry of a mutation.
func TestProductionIAMClientDoesNotRetryAWriteInsideTheSDK(t *testing.T) {
	srv := &iamThrottleOnce{}
	cfg := awssdk.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""), HTTPClient: &http.Client{Transport: srv}}
	lim, _ := ratelimit.New(ratelimit.ForParallelDeploys(1))
	c := productionClients(cfg, "123456789012", lim)
	if _, ok := c.IAM.(*resources.AWSIAM); !ok {
		t.Fatalf("IAM is %T", c.IAM)
	}
	_, err := c.IAM.CreateRole(t.Context(), "r", []string{"lambda.amazonaws.com"}, "draft-deploy", nil)
	if err == nil || srv.calls.Load() != 1 {
		t.Fatalf("err %v after %d requests, want the throttle after exactly 1", err, srv.calls.Load())
	}
}
