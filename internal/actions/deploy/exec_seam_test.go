package deploy

// Exec-level guards of the recoverable hook, restored after the REG-1 harness was
// retired (eb20eb5). They run ExecWith for real over an in-process AWS endpoint:
// Lambda is served by testkit/fakes, the rest of the dependencies are fakes (the
// account, service.pkl, the build). One scenario only: a new function, direct
// strategy, no rollout waits (the old "new-function-creates-alias" without the
// gradual policy).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const seamFn = "svc-dev-handler"

// seamEndpoint plays AWS for the SDK clients Exec builds: it counts the requests per
// host and records the Lambda operations; Lambda is the testkit fake, logs/events
// answer an empty JSON.
type seamEndpoint struct {
	mu     sync.Mutex
	hosts  map[string]int
	ops    []string
	lambda *fakes.Lambda
	// apigw answers the API Gateway v2 requests (host apigateway.*); nil refuses them, like any host the seam does not play.
	apigw func(req *http.Request) (*http.Response, error)
}

func newSeamEndpoint() *seamEndpoint {
	l := fakes.NewLambda(func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) })
	l.SetUpdateSettleReads(0)
	return &seamEndpoint{hosts: map[string]int{}, lambda: l}
}

func (e *seamEndpoint) seen(prefix string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for h, c := range e.hosts {
		if strings.HasPrefix(h, prefix) {
			n += c
		}
	}
	return n
}

func (e *seamEndpoint) operations() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string{}, e.ops...)
}

func (e *seamEndpoint) config() awssdk.Config {
	return awssdk.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("AKIAFAKE", "fake", ""),
		HTTPClient:  &http.Client{Transport: e},
		Retryer:     func() awssdk.Retryer { return awssdk.NopRetryer{} },
	}
}

func seamResp(status int, v any) *http.Response {
	b, _ := json.Marshal(v)
	if v == nil {
		b = nil
	}
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: h, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}
}

func seamReply(out any, err error) (*http.Response, error) {
	if err == nil {
		return seamResp(200, out), nil
	}
	status, typ := 500, "ServiceException"
	var nf *types.ResourceNotFoundException
	var cf *types.ResourceConflictException
	switch {
	case errors.As(err, &nf):
		status, typ = 404, "ResourceNotFoundException"
	case errors.As(err, &cf):
		status, typ = 409, "ResourceConflictException"
	}
	r := seamResp(status, map[string]string{"Message": err.Error()})
	r.Header.Set("X-Amzn-Errortype", typ)
	return r, nil
}

var seamFunctions = regexp.MustCompile(`^/(?:2015-03-31|2017-10-31|2019-09-30|2019-09-25)/functions(?:/([^/]+)(?:/(.*))?)?$`)

func (e *seamEndpoint) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	host := req.URL.Host
	e.mu.Lock()
	e.hosts[host]++
	e.mu.Unlock()
	switch {
	case strings.HasPrefix(host, "logs."), strings.HasPrefix(host, "events."):
		return seamResp(200, map[string]any{}), nil
	case strings.HasPrefix(host, "apigateway.") && e.apigw != nil:
		return e.apigw(req)
	case !strings.HasPrefix(host, "lambda."):
		return nil, fmt.Errorf("seam endpoint: unexpected AWS host %q", host)
	}
	ctx, path, m, q := req.Context(), req.URL.EscapedPath(), req.Method, req.URL.Query()
	op := func(name string) {
		e.mu.Lock()
		e.ops = append(e.ops, name)
		e.mu.Unlock()
	}
	if strings.HasPrefix(path, "/2015-03-31/event-source-mappings") {
		op("ListEventSourceMappings")
		return seamResp(200, map[string]any{"EventSourceMappings": []any{}}), nil
	}
	if tm := regexp.MustCompile(`^/2017-03-31/tags/(.+)$`).FindStringSubmatch(path); tm != nil {
		arn, _ := url.PathUnescape(tm[1])
		switch m {
		case http.MethodGet:
			op("ListTags")
			out, err := e.lambda.ListTags(ctx, &lambda.ListTagsInput{Resource: awssdk.String(arn)})
			return seamReply(out, err)
		case http.MethodPost:
			op("TagResource")
			in := &lambda.TagResourceInput{}
			_ = json.Unmarshal(body, in)
			in.Resource = awssdk.String(arn)
			out, err := e.lambda.TagResource(ctx, in)
			return seamReply(out, err)
		}
	}
	fm := seamFunctions.FindStringSubmatch(path)
	if fm == nil {
		return nil, fmt.Errorf("seam endpoint: unhandled Lambda request %s %s", m, path)
	}
	fn, _ := url.PathUnescape(fm[1])
	rest, qual := fm[2], q.Get("Qualifier")
	if name, alias, ok := strings.Cut(fn, ":"); ok && qual == "" {
		fn, qual = name, alias
	}
	var qp *string
	if qual != "" {
		qp = awssdk.String(qual)
	}
	switch {
	case fm[1] == "" && m == http.MethodPost:
		op("CreateFunction")
		in := &lambda.CreateFunctionInput{}
		_ = json.Unmarshal(body, in)
		out, err := e.lambda.CreateFunction(ctx, in)
		return seamReply(out, err)
	case rest == "" && m == http.MethodGet:
		op("GetFunction")
		out, err := e.lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: awssdk.String(fn), Qualifier: qp})
		if out != nil && out.Configuration != nil {
			c := *out.Configuration
			c.LastUpdateStatus = types.LastUpdateStatusSuccessful
			out.Configuration = &c
		}
		return seamReply(out, err)
	case rest == "concurrency" && m == http.MethodPut:
		op("PutFunctionConcurrency")
		in := &lambda.PutFunctionConcurrencyInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName = awssdk.String(fn)
		out, err := e.lambda.PutFunctionConcurrency(ctx, in)
		return seamReply(out, err)
	case rest == "versions" && m == http.MethodPost:
		op("PublishVersion")
		in := &lambda.PublishVersionInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName = awssdk.String(fn)
		out, err := e.lambda.PublishVersion(ctx, in)
		return seamReply(out, err)
	case rest == "versions" && m == http.MethodGet:
		op("ListVersionsByFunction")
		out, err := e.lambda.ListVersionsByFunction(ctx, &lambda.ListVersionsByFunctionInput{FunctionName: awssdk.String(fn)})
		return seamReply(out, err)
	case rest == "aliases" && m == http.MethodPost:
		op("CreateAlias")
		in := &lambda.CreateAliasInput{}
		_ = json.Unmarshal(body, in)
		in.FunctionName = awssdk.String(fn)
		out, err := e.lambda.CreateAlias(ctx, in)
		return seamReply(out, err)
	case rest == "aliases" && m == http.MethodGet: // pruning lists them; the fake has no ListAliases
		op("ListAliases")
		return seamResp(200, map[string]any{"Aliases": []any{}}), nil
	case strings.HasPrefix(rest, "aliases/") && m == http.MethodGet:
		op("GetAlias")
		name, _ := url.PathUnescape(strings.TrimPrefix(rest, "aliases/"))
		out, err := e.lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: awssdk.String(fn), Name: awssdk.String(name)})
		return seamReply(out, err)
	case rest == "invocations" && m == http.MethodPost:
		op("Invoke")
		return seamResp(200, map[string]any{"statusCode": 200}), nil
	}
	return nil, fmt.Errorf("seam endpoint: unhandled Lambda request %s %s", m, path)
}

// seamCounting is the client factory the hook receives: it counts the factories built
// and the DynamoDB and S3 clients asked of them (since actions/deploy imports recovery,
// the dependency graph can no longer say "no recovery client").
type seamCounting struct {
	mu                 sync.Mutex
	factories, ddb, s3 int
}

func (c *seamCounting) newFactory(awssdk.Config, string) recovery.IdentityClientFactory {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.factories++
	return seamClients{c: c}
}

type seamClients struct{ c *seamCounting }

func (f seamClients) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	f.c.ddb++
	return fakeddb.NewDynamoDB("state"), nil
}

func (f seamClients) NewS3(context.Context) (awsapi.S3, error) {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	f.c.s3++
	return fakes.NewS3(nil), nil
}

func (seamClients) Identity(context.Context) (string, string, error) { return "", "", nil }

func (c *seamCounting) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.factories + c.ddb + c.s3
}

func seamBlankEnv(string) string { return "" }

// seamRun is what one ExecWith produced.
type seamRun struct {
	err   error
	order []string // the dependencies Exec called, in order
	e     *seamEndpoint
}

// runSeam runs ExecWith for a new function (direct strategy) with the fake
// dependencies; mutate wires the Recovery hook.
func runSeam(t *testing.T, mutate func(*Deps)) seamRun {
	t.Helper()
	return runSeamWith(t, nil, mutate)
}

// runSeamWith is runSeam with an API Gateway played by apigw (nil: the host is refused).
func runSeamWith(t *testing.T, apigw func(*http.Request) (*http.Response, error), mutate func(*Deps)) seamRun {
	t.Helper()
	e := newSeamEndpoint()
	e.apigw = apigw
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "cmd", "handler"), 0o755); err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{"service.pkl": "", filepath.Join("cmd", "handler", "main.go"): "package main\n\nfunc main() {}\n"} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if apigw != nil {
		// A service with an HTTP API asks git for the revision it deploys.
		for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "seed"}} {
			if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	zero := 10
	svc := &config.ServiceConfig{
		Stage: "dev", Region: "us-east-1", Name: "svc", Role: "arn:aws:iam::123456789012:role/svc-dev-role",
		Runtime: "provided.al2023", Architecture: "arm64", Timeout: 30, MemorySize: 256, LogRetention: 14, Alias: "live",
		Environment: map[string]string{"LOG_LEVEL": "info"}, Tags: map[string]string{"service": "svc", "stage": "dev"},
		Functions: map[string]config.FunctionConfig{"handler": {Concurrency: &zero, AllowUnsafeDeploy: true}},
		Skipped:   []string{"nightly"}, // disabled for the stage by the PKL
	}
	var mu sync.Mutex
	run := seamRun{e: e}
	add := func(s string) {
		mu.Lock()
		run.order = append(run.order, s)
		mu.Unlock()
	}
	deps := DefaultDeps()
	deps.LoadAWSConfig = func(context.Context, string) (awssdk.Config, error) {
		add("LoadAWSConfig")
		return e.config(), nil
	}
	deps.GetAccountID = func(context.Context, awssdk.Config) (string, error) {
		add("GetAccountID")
		return "123456789012", nil
	}
	deps.LoadServiceConfig = func(context.Context, string, string, string, string) (*config.ServiceConfig, error) {
		add("LoadServiceConfig")
		return svc, nil
	}
	deps.BuildAppConfig = func(context.Context, string, string, string) error {
		add("BuildAppConfig")
		return nil
	}
	deps.NewBuilder = func(string, string, string) Packager {
		add("NewBuilder")
		return seamPackager{}
	}
	if mutate != nil {
		mutate(&deps)
	}
	opts := Options{ServiceDir: dir, Stage: "dev", KeepVersions: 5, Rollout: "direct"}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run.err = ExecWith(ctx, opts, deps)
	return run
}

type seamPackager struct{}

func (seamPackager) BuildAndPackage(context.Context) (string, error) {
	dir, err := os.MkdirTemp("", "seam-zip-*") // Exec removes filepath.Dir(zip)
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "bootstrap.zip")
	return p, os.WriteFile(p, []byte("zip-v2"), 0o600)
}

func seamOffHook(c *seamCounting) func(*Deps) {
	return func(d *Deps) {
		d.Recovery = &Recovery{Flags: recovery.Config{}, Getenv: seamBlankEnv, NewFactory: c.newFactory}
	}
}

// TestNoFlagsExecCreatesNoRecoveryClients: Exec with empty flags builds no DynamoDB
// or S3 client. Two independent counters: the client factory the hook receives is
// never asked for a client (nor built), and the AWS config every client of Exec derives
// from sees no request to either service.
func TestNoFlagsExecCreatesNoRecoveryClients(t *testing.T) {
	var c seamCounting
	run := runSeam(t, seamOffHook(&c))
	if run.err != nil {
		t.Fatalf("Exec: %v", run.err)
	}
	if n := run.e.seen("lambda."); n == 0 {
		t.Fatal("no Lambda request reached the endpoint: the check would pass vacuously")
	}
	if c.factories != 0 || c.ddb != 0 || c.s3 != 0 {
		t.Errorf("recovery clients created with no flags: factories=%d dynamodb=%d s3=%d", c.factories, c.ddb, c.s3)
	}
	for _, svc := range []string{"dynamodb.", "s3.", "s3-"} {
		if n := run.e.seen(svc); n != 0 {
			t.Errorf("%d request(s) to %s*: a recovery client was created and used", n, svc)
		}
	}
}

// TestHalfConfiguredRecoveryFailsBeforeAnyAWSCall: only one of the two settings is
// an error, and it is reported before Exec loads credentials or touches AWS (never
// "off" by accident).
func TestHalfConfiguredRecoveryFailsBeforeAnyAWSCall(t *testing.T) {
	for name, flags := range map[string]recovery.Config{
		"table only":  {StateTable: "t"},
		"bucket only": {PackageBucket: "b"},
	} {
		t.Run(name, func(t *testing.T) {
			var c seamCounting
			run := runSeam(t, func(d *Deps) {
				d.Recovery = &Recovery{Flags: flags, Getenv: seamBlankEnv, NewFactory: c.newFactory}
			})
			if !errors.Is(run.err, recovery.ErrIncompleteConfig) {
				t.Fatalf("err = %v", run.err)
			}
			if n := len(run.e.operations()); n != 0 || len(run.order) != 0 || c.total() != 0 || run.e.seen("") != 0 {
				t.Fatalf("AWS or the factory were touched: calls %d, deps %v, clients %d", n, run.order, c.total())
			}
		})
	}
}

// TestRecoveryRefusesOutsideCI: the owner of the lease is the CI run; without
// GITHUB_RUN_ID the mode stops before it compiles or creates a client.
func TestRecoveryRefusesOutsideCI(t *testing.T) {
	var c seamCounting
	prepared := false
	run := runSeam(t, func(d *Deps) {
		d.Recovery = &Recovery{
			Flags: recovery.Config{StateTable: "state", PackageBucket: "bucket"}, Getenv: seamBlankEnv, NewFactory: c.newFactory,
			Package: func(context.Context, Options, PackageRequest) (string, error) {
				prepared = true
				return "h", nil
			},
		}
	})
	if run.err == nil || !strings.Contains(run.err.Error(), "GITHUB_RUN_ID") || prepared || c.total() != 0 {
		t.Fatalf("err %v, prepared %v, clients %d", run.err, prepared, c.total())
	}
}

// TestExitErrorNeverCarriesCodeZero: a recoverable deploy that returns an error with a
// report whose exit code is 0 must still exit non-zero (cmd would Exitf(0) with an error).
func TestExitErrorNeverCarriesCodeZero(t *testing.T) {
	var c seamCounting
	env := map[string]string{"GITHUB_RUN_ID": "1", "GITHUB_RUN_ATTEMPT": "1", "GITHUB_SHA": testGitSHA}
	run := runSeam(t, func(d *Deps) {
		d.Recovery = &Recovery{
			Flags: recovery.Config{StateTable: "state", PackageBucket: "bucket"}, Getenv: func(k string) string { return env[k] }, NewFactory: c.newFactory,
			Package: func(context.Context, Options, PackageRequest) (string, error) { return "h", nil },
			Deploy: func(context.Context, runpkg.Deps, runpkg.Input) (runpkg.Report, error) {
				return runpkg.Report{Result: "FAILED", ExitCode: 0}, errors.New("failed")
			},
		}
	})
	var ee *ExitError
	if !errors.As(run.err, &ee) || ee.Code < 1 {
		t.Fatalf("err = %v", run.err)
	}
}

// TestEnabledRecoveryRunsTheHookInsteadOfTheDefaultDeploy: with both settings the
// hook takes over at its insertion point: the factory gives the two clients, the
// package comes from `prepare`, run.Deploy gets an Input with the owner of the CI
// run and the request id, the result file is written, and none of the steps of the
// default deploy (build, IAM role, SSM, functions) runs.
func TestEnabledRecoveryRunsTheHookInsteadOfTheDefaultDeploy(t *testing.T) {
	var c seamCounting
	var got runpkg.Input
	var gotDeps runpkg.Deps
	resultFile := filepath.Join(t.TempDir(), "result.json")
	env := map[string]string{"GITHUB_RUN_ID": "4821", "GITHUB_RUN_ATTEMPT": "2", "GITHUB_SHA": testGitSHA, runpkg.EnvResultFile: resultFile}
	run := runSeam(t, func(d *Deps) {
		d.Recovery = &Recovery{
			Flags:      recovery.Config{StateTable: "state", PackageBucket: "bucket", RequestID: "req-7"},
			Getenv:     func(k string) string { return env[k] },
			NewFactory: c.newFactory,
			Package: func(context.Context, Options, PackageRequest) (string, error) {
				return "hash-1", nil
			},
			Deploy: func(_ context.Context, rd runpkg.Deps, in runpkg.Input) (runpkg.Report, error) {
				got, gotDeps = in, rd
				return runpkg.Report{Result: "BLOCKED", Reason: "DRIFT", OperationID: "op-1", TraceID: "t", ExitCode: runpkg.ExitBlocked}, errors.New("blocked")
			},
		}
	})
	var ee *ExitError
	if !errors.As(run.err, &ee) || ee.Code != runpkg.ExitBlocked {
		t.Fatalf("Exec returned %v, want an ExitError with the blocked code", run.err)
	}
	if c.factories != 1 || c.ddb != 1 || c.s3 != 1 {
		t.Fatalf("factories=%d dynamodb=%d s3=%d, want one of each", c.factories, c.ddb, c.s3)
	}
	if got.PackageHash != "hash-1" || got.ReleaseSHA != testGitSHA || got.RequestID != "req-7" || got.Owner.RunID != "4821/2" || got.RunAttempt != 2 || got.Service == "" || got.Alias == "" {
		t.Fatalf("input = %+v", got)
	}
	if gotDeps.Bucket != "bucket" || gotDeps.ResolveEnv == nil || gotDeps.Clients.Lambda == nil || gotDeps.Clients.API == nil {
		t.Fatalf("deps = %+v", gotDeps)
	}
	raw, err := os.ReadFile(resultFile)
	if err != nil || !strings.Contains(string(raw), `"result": "BLOCKED"`) || !strings.Contains(string(raw), `"traceId": "t"`) {
		t.Fatalf("result file %q: %v", raw, err)
	}
	if !strings.Contains(string(raw), `"skippedFunctions": [`) || !strings.Contains(string(raw), `"nightly"`) {
		t.Fatalf("the result file does not list the function the stage disables: %s", raw)
	}
	if run.e.seen("lambda.") == 0 {
		t.Fatal("no Lambda request reached the endpoint (the role check): the check would pass vacuously")
	}
	for _, step := range run.order {
		if step == "BuildAppConfig" || step == "NewBuilder" {
			t.Errorf("the default deploy ran %s after the hook took over", step)
		}
	}
	for _, op := range run.e.operations() {
		if op == "CreateFunction" || op == "PublishVersion" || op == "CreateAlias" {
			t.Errorf("the default deploy changed Lambda (%s) after the hook took over", op)
		}
	}
}

// A refused rollout configuration stops the deploy before anything is reserved, and outcome.json (config_error) lists every
// problem, not only the first.
func TestRefusedRolloutWritesEveryProblemToTheOutcome(t *testing.T) {
	var c seamCounting
	outcomeFile := filepath.Join(t.TempDir(), "outcome.json")
	env := map[string]string{"GITHUB_RUN_ID": "4821", "GITHUB_RUN_ATTEMPT": "2", "GITHUB_SHA": testGitSHA, EnvOutcomeFile: outcomeFile}
	sec := func(v int) *int { return &v }
	run := runSeam(t, func(d *Deps) {
		d.Recovery = &Recovery{
			Flags:      recovery.Config{StateTable: "state", PackageBucket: "bucket", RequestID: "req-7"},
			Getenv:     func(k string) string { return env[k] },
			NewFactory: c.newFactory,
		}
		load := d.LoadServiceConfig
		d.LoadServiceConfig = func(ctx context.Context, dir, stage, account, region string) (*config.ServiceConfig, error) {
			svc, err := load(ctx, dir, stage, account, region)
			if svc != nil {
				svc.Rollout = &config.RolloutSettings{StepSeconds: sec(30), BakeSeconds: sec(30), WatchSeconds: sec(90)}
			}
			return svc, err
		}
	})
	if !errors.Is(run.err, strategy.ErrInvalid) || len(strategy.Problems(run.err)) != 3 {
		t.Fatalf("Exec returned %v, want the 3 rollout problems", run.err)
	}
	if c.factories != 0 {
		t.Fatalf("a refused rollout built %d recovery client factories", c.factories)
	}
	raw, err := os.ReadFile(outcomeFile)
	if err != nil {
		t.Fatal(err)
	}
	var o struct{ ID, Why string }
	if err := json.Unmarshal(raw, &o); err != nil || o.ID != "config_error" || strings.Count(o.Why, "\n  - stage dev: ") != 3 || !strings.Contains(o.Why, "rollout.watchSeconds to at most 60") {
		t.Fatalf("outcome %s: %v", raw, err)
	}
}
