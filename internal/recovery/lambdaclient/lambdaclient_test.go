package lambdaclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	awsratelimit "github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go/middleware"

	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// lambdaServer answers every request with the next scripted reply of its operation (the path says which
// one), then with a success; it counts what reaches the wire.
type lambdaServer struct {
	mu      sync.Mutex
	script  map[string][]func() (*http.Response, error)
	calls   map[string]int
	totalIO atomic.Int64
}

func newServer() *lambdaServer {
	return &lambdaServer{script: map[string][]func() (*http.Response, error){}, calls: map[string]int{}}
}

func opOf(r *http.Request) string {
	p := r.URL.Path
	switch {
	case strings.Contains(p, "/aliases/") && r.Method == http.MethodGet:
		return "GetAlias"
	case strings.Contains(p, "/aliases/") && r.Method == http.MethodPut:
		return "UpdateAlias"
	case strings.HasSuffix(p, "/versions") && r.Method == http.MethodPost:
		return "PublishVersion"
	case strings.HasSuffix(p, "/configuration") && r.Method == http.MethodPut:
		return "UpdateFunctionConfiguration"
	case strings.HasSuffix(p, "/functions") && r.Method == http.MethodPost:
		return "CreateFunction"
	case strings.HasSuffix(p, "/invocations"):
		return "Invoke"
	}
	return r.Method + " " + p
}

func (s *lambdaServer) RoundTrip(r *http.Request) (*http.Response, error) {
	op := opOf(r)
	s.mu.Lock()
	s.calls[op]++
	var next func() (*http.Response, error)
	if q := s.script[op]; len(q) > 0 {
		next, s.script[op] = q[0], q[1:]
	}
	s.mu.Unlock()
	s.totalIO.Add(1)
	if next != nil {
		return next()
	}
	return reply(200, "", `{"AliasArn":"arn:ok","FunctionVersion":"1","Version":"1"}`), nil
}

func (s *lambdaServer) count(op string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls[op] }

func reply(code int, errType, body string) *http.Response {
	h := http.Header{"Content-Type": {"application/json"}}
	if errType != "" {
		h.Set("X-Amzn-Errortype", errType)
	}
	return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func throttled() (*http.Response, error) {
	return reply(429, "TooManyRequestsException", `{"message":"Rate exceeded","Type":"User"}`), nil
}

type timeout struct{}

func (timeout) Error() string   { return "i/o timeout" }
func (timeout) Timeout() bool   { return true }
func (timeout) Temporary() bool { return true }

func config(srv *lambdaServer) awssdk.Config {
	return awssdk.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""),
		HTTPClient: &http.Client{Transport: srv}}
}

// instant is a Clock that does not wait.
type instant struct {
	mu  sync.Mutex
	now time.Time
}

func (c *instant) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *instant) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return ctx.Err()
}

func limiter(t *testing.T) *ratelimit.Limiter {
	t.Helper()
	cfg := ratelimit.DefaultConfig()
	cfg.Clock = &instant{now: time.Unix(1_000_000, 0)}
	l, err := ratelimit.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func fast(l *ratelimit.Limiter) ratelimit.Option {
	return ratelimit.WithReadPolicy(ratelimit.ReadPolicy{Clock: &instant{now: time.Unix(1_000_000, 0)}})
}

var (
	getAlias = &lambda.GetAliasInput{FunctionName: awssdk.String("f"), Name: awssdk.String("live")}
	updAlias = &lambda.UpdateAliasInput{FunctionName: awssdk.String("f"), Name: awssdk.String("live"), FunctionVersion: awssdk.String("2")}
	publish  = &lambda.PublishVersionInput{FunctionName: awssdk.String("f")}
)

// resetProcess gives the test a process Limiter of its own.
func resetProcess(t *testing.T) {
	t.Helper()
	procMu.Lock()
	procLimiter, procParallel, retired = nil, 0, nil
	procMu.Unlock()
	t.Cleanup(func() {
		procMu.Lock()
		procLimiter, procParallel, retired = nil, 0, nil
		procMu.Unlock()
	})
}

// The client of the recoverable mode: a throttled read is sent again by the decorator (each attempt through the
// Limiter), a throttled write and a timeout or a 5xx of a write are sent ONCE (the SDK retryer is off).
func TestLambdaRetriesReadsAndNeverBlindlyRepeatsAWrite(t *testing.T) {
	srv := newServer()
	srv.script["GetAlias"] = []func() (*http.Response, error){throttled, throttled}
	srv.script["UpdateAlias"] = []func() (*http.Response, error){throttled, throttled}
	srv.script["PublishVersion"] = []func() (*http.Response, error){func() (*http.Response, error) { return nil, timeout{} }}
	l := limiter(t)
	c := Lambda(config(srv), l, fast(l))

	if out, err := c.GetAlias(t.Context(), getAlias); err != nil || awssdk.ToString(out.AliasArn) != "arn:ok" {
		t.Fatalf("GetAlias: %v %v", out, err)
	}
	if n := srv.count("GetAlias"); n != 3 {
		t.Fatalf("GetAlias reached AWS %d times, want 3 (2 throttles retried)", n)
	}
	if _, err := c.UpdateAlias(t.Context(), updAlias); !ratelimit.IsThrottle(err) {
		t.Fatalf("UpdateAlias err = %v, want the throttle", err)
	}
	if n := srv.count("UpdateAlias"); n != 1 {
		t.Fatalf("UpdateAlias reached AWS %d times, want 1 (the engine owns write retries)", n)
	}
	if _, err := c.PublishVersion(t.Context(), publish); err == nil {
		t.Fatal("PublishVersion: want the timeout")
	}
	if n := srv.count("PublishVersion"); n != 1 {
		t.Fatalf("PublishVersion reached AWS %d times after a timeout, want 1: a second call would publish a second version", n)
	}
	srv.script["PublishVersion"] = []func() (*http.Response, error){func() (*http.Response, error) {
		return reply(500, "ServiceException", `{"Message":"boom"}`), nil
	}}
	if _, err := c.PublishVersion(t.Context(), publish); err == nil || srv.count("PublishVersion") != 2 {
		t.Fatalf("PublishVersion after a 5xx: err %v, %d calls in all, want exactly 1 more", err, srv.count("PublishVersion"))
	}
	// Every attempt (retries included) went through the Limiter: 3 + 1 + 1 + 1.
	if got := l.Stats().Control.Calls; got != 6 {
		t.Fatalf("limiter saw %d control plane calls, want 6", got)
	}
}

func TestInvokeIsNotRetriedNorPaced(t *testing.T) {
	srv := newServer()
	srv.script["Invoke"] = []func() (*http.Response, error){throttled}
	l := limiter(t)
	c := Lambda(config(srv), l, fast(l))
	if _, err := c.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: awssdk.String("f")}); !ratelimit.IsThrottle(err) {
		t.Fatalf("err = %v", err)
	}
	if n := srv.count("Invoke"); n != 1 {
		t.Fatalf("Invoke reached AWS %d times, want 1 (the healthcheck owns its loop)", n)
	}
	if s := l.Stats(); s.Control.Calls+s.GetFunction.Calls+s.GetPolicy.Calls != 0 {
		t.Fatalf("Invoke is data plane and must not take a slot: %+v", s)
	}
}

// The classic deployer has no engine: its reads are retried like Lambda's, its writes keep the SDK retryer of
// the config (here: 3 attempts, no backoff), and only the first attempt of a write is seen by the Limiter.
func TestClassicLambdaKeepsTheSDKRetryerForWrites(t *testing.T) {
	srv := newServer()
	srv.script["GetAlias"] = []func() (*http.Response, error){throttled}
	srv.script["UpdateAlias"] = []func() (*http.Response, error){throttled, throttled}
	cfg := config(srv)
	cfg.Retryer = func() awssdk.Retryer {
		return retry.NewStandard(func(o *retry.StandardOptions) {
			o.MaxAttempts = 3
			o.Backoff = zeroBackoff{}
		})
	}
	l := limiter(t)
	c := ClassicLambda(cfg, l)

	if _, err := c.GetAlias(t.Context(), getAlias); err != nil || srv.count("GetAlias") != 2 {
		t.Fatalf("classic read: err %v, %d calls, want success on the 2nd (the decorator retries, not the SDK)", err, srv.count("GetAlias"))
	}
	if _, err := c.UpdateAlias(t.Context(), updAlias); err != nil || srv.count("UpdateAlias") != 3 {
		t.Fatalf("classic write: err %v, %d calls, want success on the 3rd (SDK retryer)", err, srv.count("UpdateAlias"))
	}
	if got := l.Stats().Control.Calls; got != 3 { // GetAlias x2 + the first UpdateAlias
		t.Fatalf("limiter saw %d calls, want 3 (a repeat inside the SDK is invisible to it)", got)
	}
}

type zeroBackoff struct{}

func (zeroBackoff) BackoffDelay(int, error) (time.Duration, error) { return 0, nil }

// A nil Limiter means the one of the process: every client built without an explicit Limiter shares it.
func TestClientsWithoutALimiterShareTheProcessOne(t *testing.T) {
	resetProcess(t)
	srv := newServer()
	a := Lambda(config(srv), nil)
	b := ClassicLambda(config(srv), nil)
	if _, err := a.GetAlias(t.Context(), getAlias); err != nil {
		t.Fatal(err)
	}
	if _, err := b.GetAlias(t.Context(), getAlias); err != nil {
		t.Fatal(err)
	}
	if got := ProcessLimiter().Stats().Control.Calls; got != 2 {
		t.Fatalf("process limiter saw %d calls, want 2 (one limiter for every client)", got)
	}
}

func TestLimiterForIsIdempotentAndSizesTheShare(t *testing.T) {
	resetProcess(t)
	l1, err := LimiterFor(3)
	if err != nil {
		t.Fatal(err)
	}
	if got := l1.Rate(ratelimit.ClassControl); got != 5 {
		t.Fatalf("rate of a share of 3 = %v, want 5", got)
	}
	l2, _ := LimiterFor(3)
	if l1 != l2 || ProcessLimiter() != l1 {
		t.Fatal("the same n must return the Limiter that is already there")
	}
	l3, _ := LimiterFor(30)
	if l3 == l1 || ProcessLimiter() != l3 || l3.Rate(ratelimit.ClassControl) != 0.5 {
		t.Fatal("a different n replaces the Limiter with the new share")
	}
	if _, err := LimiterFor(-1); !errors.Is(err, ratelimit.ErrInvalidConfig) {
		t.Fatalf("LimiterFor(-1) err = %v", err)
	}
	if ProcessLimiter() != l3 {
		t.Fatal("a refused size must leave the Limiter as it was")
	}
}

// ProcessLimiter without LimiterFor is a deploy of one service.
func TestProcessLimiterDefaultsToOneParallelDeploy(t *testing.T) {
	resetProcess(t)
	if got := ProcessLimiter().Rate(ratelimit.ClassControl); got != 10 {
		t.Fatalf("default process rate = %v, want 10", got)
	}
}

// The summary keeps the counters of a Limiter that LimiterFor replaced.
func TestSummaryIncludesRetiredLimiters(t *testing.T) {
	resetProcess(t)
	if got := Summary(); len(got) != 0 {
		t.Fatalf("summary before any client: %v", got)
	}
	srv := newServer()
	srv.script["GetAlias"] = []func() (*http.Response, error){throttled}
	if _, err := LimiterFor(1); err != nil {
		t.Fatal(err)
	}
	c := Lambda(config(srv), nil, fast(nil))
	if _, err := c.GetAlias(t.Context(), getAlias); err != nil {
		t.Fatal(err)
	}
	if _, err := LimiterFor(2); err != nil { // replaces the Limiter: its counters must survive
		t.Fatal(err)
	}
	if _, err := Lambda(config(srv), nil).UpdateAlias(t.Context(), updAlias); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(Summary(), "\n")
	for _, want := range []string{"api=GetAlias calls=2 throttled=1 retries=1", "api=UpdateAlias calls=1 throttled=0 retries=0"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
}

// Every method of the classic client goes to the client that matches it: the reads to the one without the SDK
// retryer (the decorator retries them), the writes (and Invoke) to the one with it.
func TestClassicLambdaRoutesEveryMethodToItsClient(t *testing.T) {
	var hits [2]atomic.Int64 // 0 reads, 1 writes
	mk := func(i int) *lambda.Client {
		rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
			hits[i].Add(1)
			return reply(200, "", `{}`), nil
		})
		return lambda.NewFromConfig(config(&lambdaServer{}), func(o *lambda.Options) {
			o.HTTPClient = &http.Client{Transport: rt}
			// The inputs of this test are empty shells: let them reach the wire.
			o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
				_, _ = st.Initialize.Remove("OperationInputValidation") // not every operation has one
				return nil
			})
		})
	}
	c := classicLambda{reads: mk(0), writes: mk(1), invoke: mk(1)}
	typ := reflect.TypeOf((*ratelimit.Full)(nil)).Elem()
	for i := range typ.NumMethod() {
		m := typ.Method(i)
		op := m.Name
		isRead := strings.HasPrefix(op, "Get") || strings.HasPrefix(op, "List")
		hits[0].Store(0)
		hits[1].Store(0)
		in := reflect.New(m.Type.In(1).Elem())
		for f := range in.Elem().NumField() { // the path parameters must not be empty
			if fv := in.Elem().Field(f); fv.Type() == reflect.TypeOf((*string)(nil)) && fv.CanSet() {
				fv.Set(reflect.ValueOf(awssdk.String("x")))
			}
		}
		args := []reflect.Value{reflect.ValueOf(t.Context()), in}
		func() {
			defer func() { _ = recover() }() // a request that cannot be built is not what this test is about
			_ = reflect.ValueOf(c).MethodByName(op).Call(args)
		}()
		want := 1
		if isRead {
			want = 0
		}
		if hits[want].Load() == 0 || hits[1-want].Load() != 0 {
			t.Errorf("%s reached reads=%d writes=%d, want it on the %s client only", op, hits[0].Load(), hits[1].Load(), [2]string{"reads", "writes"}[want])
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The classic healthcheck Invoke keeps what it had before the factory: the SDK default of 3 attempts in all, on a
// throttle and on a 5xx, even though the config carries the tuned 10-attempt retryer. (A write keeps those 10.)
func TestClassicInvokeKeepsTheSDKDefaultOfThreeAttempts(t *testing.T) {
	for name, reply := range map[string]func() (*http.Response, error){
		"throttle": throttled,
		"5xx":      func() (*http.Response, error) { return reply(500, "ServiceException", `{"Message":"boom"}`), nil },
	} {
		srv := newServer()
		srv.script["Invoke"] = []func() (*http.Response, error){reply, reply, reply, reply, reply, reply, reply, reply, reply, reply, reply}
		cfg := config(srv)
		cfg.Retryer = func() awssdk.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 10
				o.Backoff = zeroBackoff{}
				o.RateLimiter = awsratelimit.None
			})
		}
		c := ClassicLambda(cfg, limiter(t))
		if _, err := c.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: awssdk.String("f")}); err == nil {
			t.Fatalf("%s: want the error", name)
		}
		if n := srv.count("Invoke"); n != 3 {
			t.Errorf("%s: Invoke reached AWS %d times, want 3 (SDK default)", name, n)
		}
	}
}

func roleNotAssumable() (*http.Response, error) {
	return reply(400, "InvalidParameterValueException", `{"Message":"The role defined for the function cannot be assumed by Lambda.","Type":"User"}`), nil
}

func badParameter() (*http.Response, error) {
	return reply(400, "InvalidParameterValueException", `{"Message":"Handler is too long.","Type":"User"}`), nil
}

// instantRole makes the role propagation wait free.
func instantRole() ratelimit.Option {
	p := ratelimit.RolePropagationPolicy
	p.Clock = &instant{now: time.Unix(1_000_000, 0)}
	return ratelimit.WithRolePropagationRetry(p)
}

// Right after the role is created or changed Lambda refuses the function until IAM propagates: both clients,
// the engine's and the classic deployer's, send CreateFunction and UpdateFunctionConfiguration again, and only
// for that message.
func TestRolePropagationIsRetriedByBothClients(t *testing.T) {
	create := &lambda.CreateFunctionInput{FunctionName: awssdk.String("f"), Role: awssdk.String("arn:aws:iam::1:role/r"), Code: &types.FunctionCode{ZipFile: []byte("z")}}
	update := &lambda.UpdateFunctionConfigurationInput{FunctionName: awssdk.String("f")}

	clients := map[string]func(srv *lambdaServer) interface {
		CreateFunction(context.Context, *lambda.CreateFunctionInput, ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error)
		UpdateFunctionConfiguration(context.Context, *lambda.UpdateFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error)
	}{
		"recoverable": func(srv *lambdaServer) interface {
			CreateFunction(context.Context, *lambda.CreateFunctionInput, ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error)
			UpdateFunctionConfiguration(context.Context, *lambda.UpdateFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error)
		} {
			return Lambda(config(srv), limiter(t), instantRole())
		},
		"classic": func(srv *lambdaServer) interface {
			CreateFunction(context.Context, *lambda.CreateFunctionInput, ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error)
			UpdateFunctionConfiguration(context.Context, *lambda.UpdateFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error)
		} {
			return ClassicLambda(config(srv), limiter(t), instantRole())
		},
	}

	for name, build := range clients {
		t.Run(name, func(t *testing.T) {
			srv := newServer()
			srv.script["CreateFunction"] = []func() (*http.Response, error){roleNotAssumable, roleNotAssumable, roleNotAssumable}
			srv.script["UpdateFunctionConfiguration"] = []func() (*http.Response, error){roleNotAssumable, roleNotAssumable}
			c := build(srv)

			if _, err := c.CreateFunction(t.Context(), create); err != nil {
				t.Fatalf("CreateFunction: %v", err)
			}
			if n := srv.count("CreateFunction"); n != 4 {
				t.Fatalf("CreateFunction reached AWS %d times, want 4 (3 refusals, then success)", n)
			}
			if _, err := c.UpdateFunctionConfiguration(t.Context(), update); err != nil {
				t.Fatalf("UpdateFunctionConfiguration: %v", err)
			}
			if n := srv.count("UpdateFunctionConfiguration"); n != 3 {
				t.Fatalf("UpdateFunctionConfiguration reached AWS %d times, want 3", n)
			}

			// Any other invalid parameter is the caller's mistake: one attempt.
			srv.script["CreateFunction"] = []func() (*http.Response, error){badParameter}
			before := srv.count("CreateFunction")
			if _, err := c.CreateFunction(t.Context(), create); err == nil || srv.count("CreateFunction") != before+1 {
				t.Fatalf("another InvalidParameterValueException must not be retried: err %v, %d calls", err, srv.count("CreateFunction")-before)
			}

			// The retry is bounded: a role that never propagates fails after 6 attempts, with the AWS error.
			srv.script["CreateFunction"] = []func() (*http.Response, error){roleNotAssumable, roleNotAssumable, roleNotAssumable, roleNotAssumable, roleNotAssumable, roleNotAssumable, roleNotAssumable, roleNotAssumable}
			before = srv.count("CreateFunction")
			_, err := c.CreateFunction(t.Context(), create)
			if !ratelimit.IsRolePropagation(err) || srv.count("CreateFunction")-before != 6 {
				t.Fatalf("want the role error after 6 attempts, got err %v after %d", err, srv.count("CreateFunction")-before)
			}
		})
	}
}
