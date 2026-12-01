package observe_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const aliasLive = "live"

// writerMethods are every mutating Lambda call; Observe must never make one.
var writerMethods = []string{
	"CreateFunction", "DeleteFunction", "UpdateFunctionCode", "UpdateFunctionConfiguration",
	"PublishVersion", "CreateAlias", "UpdateAlias", "PutFunctionConcurrency",
	"DeleteFunctionConcurrency", "PutProvisionedConcurrencyConfig",
	"DeleteProvisionedConcurrencyConfig", "PutFunctionEventInvokeConfig",
	"DeleteFunctionEventInvokeConfig", "TagResource", "UntagResource",
}

func create(t *testing.T, l *fakes.Lambda, name string) {
	t.Helper()
	_, err := l.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(name),
		Runtime:      types.RuntimeProvidedal2023,
		Handler:      aws.String("bootstrap"),
		Role:         aws.String("arn:aws:iam::123:role/r"),
		MemorySize:   aws.Int32(128),
		Timeout:      aws.Int32(10),
		Layers:       []string{"arn:aws:lambda:us-east-1:1:layer:b:2", "arn:aws:lambda:us-east-1:1:layer:a:1"},
		Environment:  &types.Environment{Variables: map[string]string{"AA": "1"}},
		Code:         &types.FunctionCode{ZipFile: []byte("code-" + name)},
		Tags:         map[string]string{"service": "svc"},
	})
	if err != nil {
		t.Fatalf("CreateFunction: %v", err)
	}
}

// publishNew changes the config first: AWS publishes nothing new when
// $LATEST is unchanged since the last version.
func publishNew(t *testing.T, l *fakes.Lambda, name string, mem int32) string {
	t.Helper()
	if _, err := l.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(name), MemorySize: aws.Int32(mem)}); err != nil {
		t.Fatal(err)
	}
	return publish(t, l, name)
}

func publish(t *testing.T, l *fakes.Lambda, name string) string {
	t.Helper()
	out, err := l.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(name)})
	if err != nil {
		t.Fatalf("PublishVersion: %v", err)
	}
	return aws.ToString(out.Version)
}

func makeAlias(t *testing.T, l *fakes.Lambda, name, version string, extra map[string]float64) {
	t.Helper()
	in := &lambda.CreateAliasInput{FunctionName: aws.String(name), Name: aws.String(aliasLive), FunctionVersion: aws.String(version)}
	if extra != nil {
		in.RoutingConfig = &types.AliasRoutingConfiguration{AdditionalVersionWeights: extra}
	}
	if _, err := l.CreateAlias(t.Context(), in); err != nil {
		t.Fatalf("CreateAlias: %v", err)
	}
}

func observeOne(t *testing.T, l awsapi.LambdaReader, name string) (observeSnap, error) {
	t.Helper()
	s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "h", Name: name}})
	return observeSnap{s.Functions["h"], len(s.Functions)}, err
}

type observeSnap struct {
	model.FunctionSnapshot
	n int
}

func TestObserveFullyConfiguredFunction(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	v1 := publish(t, l, "fn")
	makeAlias(t, l, "fn", v1, nil)
	if _, err := l.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String("fn"), ReservedConcurrentExecutions: aws.Int32(5)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String("fn"), Qualifier: aws.String(aliasLive), ProvisionedConcurrentExecutions: aws.Int32(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PutFunctionEventInvokeConfig(t.Context(), &lambda.PutFunctionEventInvokeConfigInput{
		FunctionName: aws.String("fn"), Qualifier: aws.String(aliasLive),
		MaximumRetryAttempts: aws.Int32(1), MaximumEventAgeInSeconds: aws.Int32(300),
		DestinationConfig: &types.DestinationConfig{
			OnFailure: &types.OnFailure{Destination: aws.String("arn:aws:sqs:us-east-1:1:dlq")},
			OnSuccess: &types.OnSuccess{Destination: aws.String("arn:aws:sqs:us-east-1:1:ok")},
		},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := observeOne(t, l, "fn")
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	fs := got.FunctionSnapshot
	if !fs.Exists || fs.Name != "fn" || got.n != 1 {
		t.Fatalf("unexpected snapshot: %+v", got)
	}
	if fs.RevisionID == "" || fs.CodeSHA256 == "" || fs.AliasRevID == "" {
		t.Errorf("missing revision/code ids: %+v", fs)
	}
	if fs.AliasName != aliasLive || !reflect.DeepEqual(fs.AliasRouting, map[string]float64{v1: 1}) {
		t.Errorf("alias: %q %v", fs.AliasName, fs.AliasRouting)
	}
	if !reflect.DeepEqual(fs.Versions, []string{v1}) {
		t.Errorf("versions: %v", fs.Versions)
	}
	p := fs.Published
	if p.Runtime != "provided.al2023" || p.Handler != "bootstrap" || p.MemoryMB != 128 || p.TimeoutSec != 10 || p.Role != "arn:aws:iam::123:role/r" {
		t.Errorf("published: %+v", p)
	}
	if !reflect.DeepEqual(p.Layers, []string{"arn:aws:lambda:us-east-1:1:layer:b:2", "arn:aws:lambda:us-east-1:1:layer:a:1"}) {
		t.Errorf("layers must keep AWS order: %v", p.Layers)
	}
	if !reflect.DeepEqual(p.Env, map[string]string{"AA": "1"}) {
		t.Errorf("env: %v", p.Env)
	}
	if fs.ReservedConcurrency == nil || *fs.ReservedConcurrency != 5 {
		t.Errorf("reserved: %v", fs.ReservedConcurrency)
	}
	if fs.ProvisionedConcurrency == nil || *fs.ProvisionedConcurrency != 2 {
		t.Errorf("provisioned: %v", fs.ProvisionedConcurrency)
	}
	wantAsync := map[string]string{
		observe.AsyncMaxRetryAttempts: "1", observe.AsyncMaxEventAgeSeconds: "300",
		observe.AsyncOnFailure: "arn:aws:sqs:us-east-1:1:dlq", observe.AsyncOnSuccess: "arn:aws:sqs:us-east-1:1:ok",
	}
	if !reflect.DeepEqual(fs.AsyncInvoke, wantAsync) {
		t.Errorf("async: %v", fs.AsyncInvoke)
	}
	if !reflect.DeepEqual(fs.Tags, map[string]string{"service": "svc"}) {
		t.Errorf("tags: %v", fs.Tags)
	}
}

func TestObserveWeightedAliasRouting(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	v1 := publish(t, l, "fn")
	v2 := publishNew(t, l, "fn", 256)
	makeAlias(t, l, "fn", v1, map[string]float64{v2: 0.1})

	got, err := observeOne(t, l, "fn")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.AliasRouting, map[string]float64{v1: 0.9, v2: 0.1}) {
		t.Errorf("routing: %v", got.AliasRouting)
	}
	// Published config is the one of the version the alias points at (v1), not $LATEST.
	if got.Published.MemoryMB != 128 {
		t.Errorf("published memory = %d, want 128 (alias version)", got.Published.MemoryMB)
	}
}

func TestObserveFunctionWithoutAlias(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	publish(t, l, "fn")
	got, err := observeOne(t, l, "fn")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Exists || got.AliasName != "" || got.AliasRevID != "" || got.AliasRouting != nil || got.ProvisionedConcurrency != nil {
		t.Errorf("alias fields must be empty: %+v", got.FunctionSnapshot)
	}
	if !reflect.DeepEqual(got.Versions, []string{"1"}) || got.RevisionID == "" {
		t.Errorf("function-level data missing: %+v", got.FunctionSnapshot)
	}
}

func TestObserveAbsentFunctionIsNotAnError(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "here")
	s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "gone", Name: "gone"}, {Key: "here", Name: "here"}})
	if err != nil {
		t.Fatalf("absent function must not fail: %v", err)
	}
	g := s.Functions["gone"]
	if g.Exists || g.Name != "gone" || g.RevisionID != "" || g.Versions != nil {
		t.Errorf("absent entry: %+v", g)
	}
	if !s.Functions["here"].Exists {
		t.Error("present function lost")
	}
}

func TestObserveReservedConcurrencyAbsentVersusZero(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "none")
	create(t, l, "zero")
	if _, err := l.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String("zero"), ReservedConcurrentExecutions: aws.Int32(0)}); err != nil {
		t.Fatal(err)
	}
	s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "none", Name: "none"}, {Key: "zero", Name: "zero"}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Functions["none"].ReservedConcurrency != nil {
		t.Error("no reservation must be nil")
	}
	z := s.Functions["zero"].ReservedConcurrency
	if z == nil || *z != 0 {
		t.Errorf("reservation 0 must be a non-nil 0, got %v", z)
	}
}

func TestObserveProvisionedStatusesAreAllReported(t *testing.T) {
	t.Parallel()
	for _, st := range []types.ProvisionedConcurrencyStatusEnum{
		types.ProvisionedConcurrencyStatusEnumInProgress,
		types.ProvisionedConcurrencyStatusEnumReady,
		types.ProvisionedConcurrencyStatusEnumFailed,
	} {
		t.Run(string(st), func(t *testing.T) {
			t.Parallel()
			l := newFake()
			create(t, l, "fn")
			v := publish(t, l, "fn")
			makeAlias(t, l, "fn", v, nil)
			if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String("fn"), Qualifier: aws.String(aliasLive), ProvisionedConcurrentExecutions: aws.Int32(3)}); err != nil {
				t.Fatal(err)
			}
			if err := l.SetProvisionedStatus("fn", aliasLive, st, "why"); err != nil {
				t.Fatal(err)
			}
			got, err := observeOne(t, l, "fn")
			if err != nil {
				t.Fatalf("a %s config must not fail the observation: %v", st, err)
			}
			if got.ProvisionedConcurrency == nil || *got.ProvisionedConcurrency != 3 {
				t.Errorf("requested value must be reported for %s: %v", st, got.ProvisionedConcurrency)
			}
		})
	}
}

func TestObserveWithoutAsyncConfigOrProvisioned(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	v := publish(t, l, "fn")
	makeAlias(t, l, "fn", v, nil)
	got, err := observeOne(t, l, "fn")
	if err != nil {
		t.Fatalf("NotFound for async/provisioned means none: %v", err)
	}
	if got.AsyncInvoke != nil || got.ProvisionedConcurrency != nil {
		t.Errorf("want nil: %v %v", got.AsyncInvoke, got.ProvisionedConcurrency)
	}
}

func TestObserveAsyncPartialConfig(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	v := publish(t, l, "fn")
	makeAlias(t, l, "fn", v, nil)
	if _, err := l.PutFunctionEventInvokeConfig(t.Context(), &lambda.PutFunctionEventInvokeConfigInput{FunctionName: aws.String("fn"), Qualifier: aws.String(aliasLive), MaximumRetryAttempts: aws.Int32(0)}); err != nil {
		t.Fatal(err)
	}
	got, err := observeOne(t, l, "fn")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.AsyncInvoke, map[string]string{observe.AsyncMaxRetryAttempts: "0"}) {
		t.Errorf("only the fields AWS returned: %v", got.AsyncInvoke)
	}
}

func TestObserveVersionsSortedNumerically(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	var want []string
	for i := 1; i <= 12; i++ {
		want = append(want, publishNew(t, l, "fn", int32(128+i)))
	}
	got, err := observeOne(t, l, "fn")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Versions, want) || got.Versions[9] != "10" {
		t.Errorf("versions: %v", got.Versions)
	}
}

// pagedLambda serves ListVersionsByFunction in pages, which the base fake does not.
type pagedLambda struct {
	*fakes.Lambda
	pageSize int
	calls    int
	stuck    bool // always return the same marker
}

func (p *pagedLambda) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, _ ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	p.calls++
	all, err := p.Lambda.ListVersionsByFunction(ctx, &lambda.ListVersionsByFunctionInput{FunctionName: in.FunctionName})
	if err != nil {
		return nil, err
	}
	start := 0
	if in.Marker != nil {
		if _, err := fmt.Sscanf(*in.Marker, "m%d", &start); err != nil {
			return nil, err
		}
	}
	end := min(start+p.pageSize, len(all.Versions))
	out := &lambda.ListVersionsByFunctionOutput{Versions: all.Versions[start:end]}
	if end < len(all.Versions) {
		out.NextMarker = aws.String(fmt.Sprintf("m%d", end))
		if p.stuck {
			out.NextMarker = aws.String("m0")
		}
	}
	return out, nil
}

func TestObservePaginatesVersions(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	var want []string
	for i := range 25 {
		want = append(want, publishNew(t, l, "fn", int32(130+i)))
	}
	p := &pagedLambda{Lambda: l, pageSize: 4}
	got, err := observeOne(t, p, "fn")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Versions, want) {
		t.Errorf("versions across pages: %v", got.Versions)
	}
	if p.calls < 7 {
		t.Errorf("expected several pages, got %d calls", p.calls)
	}
}

func TestObserveRepeatedMarkerFailsInsteadOfLooping(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	for i := range 6 {
		publishNew(t, l, "fn", int32(130+i))
	}
	_, err := observeOne(t, &pagedLambda{Lambda: l, pageSize: 2, stuck: true}, "fn")
	if !errors.Is(err, observe.ErrPaginationLoop) {
		t.Fatalf("want ErrPaginationLoop, got %v", err)
	}
}

func TestObserveAccessDeniedFailsEverything(t *testing.T) {
	t.Parallel()
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not allowed"}
	for _, method := range []string{"GetFunction", "GetAlias", "ListVersionsByFunction", "GetProvisionedConcurrencyConfig", "GetFunctionEventInvokeConfig"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			l := newFake()
			for _, n := range []string{"a", "b", "c"} {
				create(t, l, n)
				v := publish(t, l, n)
				makeAlias(t, l, n, v, nil)
			}
			l.RejectNext(method, denied)
			s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "a", Name: "a"}, {Key: "b", Name: "b"}, {Key: "c", Name: "c"}})
			if err == nil {
				t.Fatal("expected an error, got a (possibly partial) snapshot")
			}
			if s.Functions != nil {
				t.Errorf("no partial snapshot on error: %v", s.Functions)
			}
			var oe *observe.Error
			if !errors.As(err, &oe) || oe.Op != method || oe.Function == "" {
				t.Errorf("want typed *observe.Error for %s, got %#v", method, err)
			}
			var api smithy.APIError
			if !errors.As(err, &api) || api.ErrorCode() != "AccessDeniedException" {
				t.Errorf("the AWS error must stay reachable with errors.As: %v", err)
			}
		})
	}
}

func TestObserveCancelledContext(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s, err := observe.Observe(ctx, l, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	var oe *observe.Error
	if !errors.Is(err, context.Canceled) || !errors.As(err, &oe) {
		t.Fatalf("want a typed *observe.Error wrapping context.Canceled, got %v", err)
	}
	if s.Functions != nil {
		t.Error("no snapshot on cancel")
	}
	if l.CallCount("GetFunction") != 0 {
		t.Error("no AWS call after cancellation")
	}
}

func TestObserveIsDeterministic(t *testing.T) {
	t.Parallel()
	l := newFake()
	var targets []observe.Target
	for i := range 9 {
		n := fmt.Sprintf("fn-%d", 8-i)
		create(t, l, n)
		v := publish(t, l, n)
		makeAlias(t, l, n, v, nil)
		targets = append(targets, observe.Target{Key: n, Name: n})
	}
	first, err := observe.Observe(t.Context(), l, aliasLive, targets)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		next, err := observe.Observe(t.Context(), l, aliasLive, targets)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(first, next) {
			t.Fatal("two observations of an unchanged AWS differ")
		}
	}
	// Input order does not matter either.
	slices := append([]observe.Target(nil), targets...)
	for i, j := 0, len(slices)-1; i < j; i, j = i+1, j-1 {
		slices[i], slices[j] = slices[j], slices[i]
	}
	rev, err := observe.Observe(t.Context(), l, aliasLive, slices)
	if err != nil || !reflect.DeepEqual(first, rev) {
		t.Fatalf("input order changed the snapshot: %v", err)
	}
}

func TestObserveKeyDiffersFromAWSName(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "svc-dev-handler")
	s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "handler", Name: "svc-dev-handler"}})
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := s.Functions["handler"]; !ok || f.Name != "svc-dev-handler" || !f.Exists {
		t.Errorf("snapshot is keyed by function key with the AWS name inside: %+v", s.Functions)
	}
}

func TestObserveRejectsBadInput(t *testing.T) {
	t.Parallel()
	l := newFake()
	cases := map[string]struct {
		alias   string
		targets []observe.Target
	}{
		"empty alias":   {"", []observe.Target{{Key: "a", Name: "a"}}},
		"empty name":    {aliasLive, []observe.Target{{Key: "a"}}},
		"empty key":     {aliasLive, []observe.Target{{Name: "a"}}},
		"duplicate key": {aliasLive, []observe.Target{{Key: "a", Name: "a"}, {Key: "a", Name: "b"}}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := observe.Observe(t.Context(), l, c.alias, c.targets); !errors.Is(err, observe.ErrInvalidInput) {
				t.Errorf("want ErrInvalidInput, got %v", err)
			}
		})
	}
}

func TestObserveNoTargetsGivesEmptySnapshot(t *testing.T) {
	t.Parallel()
	s, err := observe.Observe(t.Context(), newFake(), aliasLive, nil)
	if err != nil || s.Functions == nil || len(s.Functions) != 0 {
		t.Fatalf("got %+v, %v", s, err)
	}
}

// readerOnly exposes nothing but the read-only surface. Observe takes an
// awsapi.LambdaReader, so by signature it cannot reach a writer.
type readerOnly struct{ awsapi.LambdaReader }

func TestObserveIsReadOnly(t *testing.T) {
	t.Parallel()
	// 1. The signature: the reader parameter is exactly awsapi.LambdaReader,
	// whose method set has no mutating call.
	rt := reflect.TypeOf(observe.Observe)
	readerT := reflect.TypeFor[awsapi.LambdaReader]()
	if rt.In(1) != readerT {
		t.Fatalf("Observe must take awsapi.LambdaReader, takes %v", rt.In(1))
	}
	for _, w := range writerMethods {
		if _, ok := readerT.MethodByName(w); ok {
			t.Errorf("LambdaReader exposes writer %s", w)
		}
	}
	// 2. Behaviour: a full observation makes zero write calls on the fake.
	l := newFake()
	create(t, l, "fn")
	v := publish(t, l, "fn")
	makeAlias(t, l, "fn", v, nil)
	before := map[string]int{}
	for _, w := range writerMethods {
		before[w] = l.CallCount(w)
	}
	if _, err := observe.Observe(t.Context(), readerOnly{l}, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}, {Key: "x", Name: "missing"}}); err != nil {
		t.Fatal(err)
	}
	for _, w := range writerMethods {
		if got := l.CallCount(w); got != before[w] {
			t.Errorf("%s was called by Observe", w)
		}
	}
}

// hook wraps the fake so tests can intercept reads. Each hook gets the real
// result and may replace it.
type hook struct {
	*fakes.Lambda
	getFunction  func(in *lambda.GetFunctionInput, out *lambda.GetFunctionOutput, err error) (*lambda.GetFunctionOutput, error)
	getAlias     func(out *lambda.GetAliasOutput, err error) (*lambda.GetAliasOutput, error)
	listVersions func(out *lambda.ListVersionsByFunctionOutput, err error) (*lambda.ListVersionsByFunctionOutput, error)
	beforeAsync  func()
	tagsResource atomic.Pointer[string]
	asyncCalls   atomic.Int32
}

func (h *hook) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := h.Lambda.GetFunction(ctx, in, o...)
	if h.getFunction != nil {
		return h.getFunction(in, out, err)
	}
	return out, err
}

func (h *hook) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	out, err := h.Lambda.GetAlias(ctx, in, o...)
	if h.getAlias != nil {
		return h.getAlias(out, err)
	}
	return out, err
}

func (h *hook) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	out, err := h.Lambda.ListVersionsByFunction(ctx, in, o...)
	if h.listVersions != nil {
		return h.listVersions(out, err)
	}
	return out, err
}

func (h *hook) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	h.asyncCalls.Add(1)
	if h.beforeAsync != nil {
		h.beforeAsync()
	}
	return h.Lambda.GetFunctionEventInvokeConfig(ctx, in, o...)
}

func (h *hook) ListTags(ctx context.Context, in *lambda.ListTagsInput, o ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	h.tagsResource.Store(in.Resource)
	return h.Lambda.ListTags(ctx, in, o...)
}

func liveFn(t *testing.T, name string) (*fakes.Lambda, string) {
	t.Helper()
	l := newFake()
	create(t, l, name)
	v := publish(t, l, name)
	makeAlias(t, l, name, v, nil)
	return l, v
}

func deleteFn(t *testing.T, l *fakes.Lambda, name string) {
	t.Helper()
	if _, err := l.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(name)}); err != nil {
		t.Fatal(err)
	}
}

func TestObserveFunctionDeletedBeforeAliasReadFailsEverything(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	h := &hook{Lambda: l}
	h.getAlias = func(out *lambda.GetAliasOutput, err error) (*lambda.GetAliasOutput, error) {
		deleteFn(t, l, "fn")
		return l.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String("fn"), Name: aws.String(aliasLive)})
	}
	s, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if !errors.Is(err, observe.ErrFunctionVanished) || s.Functions != nil {
		t.Fatalf("a function deleted mid-read must fail the observation, got %v / %v", err, s.Functions)
	}
}

func TestObserveFunctionDeletedBeforeAsyncReadFailsEverything(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	h := &hook{Lambda: l}
	h.beforeAsync = func() { deleteFn(t, l, "fn") }
	_, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if !errors.Is(err, observe.ErrFunctionVanished) {
		t.Fatalf("want ErrFunctionVanished, got %v", err)
	}
}

func TestObserveAsyncConfigIsOnlyReadOnTheAlias(t *testing.T) {
	t.Parallel()
	l := newFake()
	create(t, l, "fn")
	// A config on $LATEST (no qualifier) must not leak into the snapshot.
	if _, err := l.PutFunctionEventInvokeConfig(t.Context(), &lambda.PutFunctionEventInvokeConfigInput{FunctionName: aws.String("fn"), MaximumRetryAttempts: aws.Int32(2)}); err != nil {
		t.Fatal(err)
	}
	h := &hook{Lambda: l}
	s, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Functions["fn"].AsyncInvoke != nil || h.asyncCalls.Load() != 0 {
		t.Errorf("without alias async config is omitted: %v (%d calls)", s.Functions["fn"].AsyncInvoke, h.asyncCalls.Load())
	}
}

func truncateLast(out *lambda.ListVersionsByFunctionOutput) *lambda.ListVersionsByFunctionOutput {
	cp := *out
	cp.Versions = out.Versions[:len(out.Versions)-1]
	return &cp
}

func TestObserveAliasMovedDuringReadIsRereadOnce(t *testing.T) {
	t.Parallel()
	l, v1 := liveFn(t, "fn")
	v2 := publishNew(t, l, "fn", 256)
	if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String("fn"), Name: aws.String(aliasLive), FunctionVersion: aws.String(v2)}); err != nil {
		t.Fatal(err)
	}
	h := &hook{Lambda: l}
	var n atomic.Int32
	h.listVersions = func(out *lambda.ListVersionsByFunctionOutput, err error) (*lambda.ListVersionsByFunctionOutput, error) {
		if n.Add(1) == 1 { // stale first list: the alias version is missing
			return truncateLast(out), err
		}
		return out, err
	}
	s, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatalf("one reread must recover: %v", err)
	}
	if !reflect.DeepEqual(s.Functions["fn"].Versions, []string{v1, v2}) {
		t.Errorf("versions: %v", s.Functions["fn"].Versions)
	}
}

func TestObserveAliasVersionMissingFromListFails(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	h := &hook{Lambda: l}
	h.listVersions = func(out *lambda.ListVersionsByFunctionOutput, err error) (*lambda.ListVersionsByFunctionOutput, error) {
		return truncateLast(out), err
	}
	_, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	var oe *observe.Error
	if !errors.Is(err, observe.ErrAliasVersionNotListed) || !errors.As(err, &oe) {
		t.Fatalf("want typed ErrAliasVersionNotListed, got %v", err)
	}
}

func TestObserveVersionedGetFunctionErrorFailsEverything(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	h := &hook{Lambda: l}
	h.getFunction = func(in *lambda.GetFunctionInput, out *lambda.GetFunctionOutput, err error) (*lambda.GetFunctionOutput, error) {
		if in.Qualifier != nil {
			return nil, &smithy.GenericAPIError{Code: "AccessDeniedException"}
		}
		return out, err
	}
	s, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	var oe *observe.Error
	if err == nil || !errors.As(err, &oe) || oe.Op != "GetFunction" || s.Functions != nil {
		t.Fatalf("want typed error from the versioned GetFunction, got %v", err)
	}
}

// Tags and reserved concurrency come from the GetFunction of $LATEST (its own
// quota bucket): an observation makes no ListTags and no GetFunctionConcurrency call.
func TestObserveReadsTagsAndReservedFromGetFunction(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	if _, err := l.TagResource(t.Context(), &lambda.TagResourceInput{Resource: aws.String(fakes.FunctionARN("fn")), Tags: map[string]string{"team": "core"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String("fn"), ReservedConcurrentExecutions: aws.Int32(0)}); err != nil {
		t.Fatal(err)
	}
	s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	fs := s.Functions["fn"]
	if fs.Tags["team"] != "core" || fs.ReservedConcurrency == nil || *fs.ReservedConcurrency != 0 {
		t.Errorf("tags=%v reserved=%v, want team=core and an explicit 0", fs.Tags, fs.ReservedConcurrency)
	}
	for _, m := range []string{"ListTags", "GetFunctionConcurrency"} {
		if n := l.CallCount(m); n != 0 {
			t.Errorf("%s was called %d times; GetFunction carries it", m, n)
		}
	}
}

func TestObserveParallelismIsBounded(t *testing.T) {
	t.Parallel()
	l := newFake()
	var targets []observe.Target
	for i := range 12 {
		n := fmt.Sprintf("fn-%02d", i)
		create(t, l, n)
		targets = append(targets, observe.Target{Key: n, Name: n})
	}
	var inflight, peak atomic.Int32
	entered := make(chan struct{}, 64) // a function without alias reads GetFunction twice
	release := make(chan struct{})
	h := &hook{Lambda: l}
	h.getFunction = func(in *lambda.GetFunctionInput, out *lambda.GetFunctionOutput, err error) (*lambda.GetFunctionOutput, error) {
		if in.Qualifier != nil {
			return out, err
		}
		cur := inflight.Add(1)
		for p := peak.Load(); cur > p; p = peak.Load() {
			if peak.CompareAndSwap(p, cur) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		inflight.Add(-1)
		return out, err
	}
	done := make(chan error, 1)
	go func() {
		_, err := observe.Observe(t.Context(), h, aliasLive, targets)
		done <- err
	}()
	for range 4 {
		<-entered
	}
	for range 50 {
		runtime.Gosched() // give a buggy 5th worker the chance to start
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if peak.Load() != 4 {
		t.Errorf("peak concurrency = %d, want exactly 4", peak.Load())
	}
}

// blockingLambda fails fn-00 and makes every other function wait for the
// context to be cancelled, so the test only finishes if cancellation works.
type blockingLambda struct {
	*fakes.Lambda
	denied  error
	started atomic.Int32
}

func (b *blockingLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	if in.Qualifier == nil {
		b.started.Add(1)
		if aws.ToString(in.FunctionName) == "fn-00" {
			return nil, b.denied
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return b.Lambda.GetFunction(ctx, in, o...)
}

func TestObserveFirstErrorCancelsTheRestWithoutHanging(t *testing.T) {
	t.Parallel()
	l := newFake()
	var targets []observe.Target
	for i := range 20 {
		n := fmt.Sprintf("fn-%02d", i)
		create(t, l, n)
		targets = append(targets, observe.Target{Key: n, Name: n})
	}
	b := &blockingLambda{Lambda: l, denied: &smithy.GenericAPIError{Code: "AccessDeniedException"}}
	_, err := observe.Observe(t.Context(), b, aliasLive, targets) // hangs if cancellation is broken
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "AccessDeniedException" {
		t.Fatalf("want the first (injected) error, got %v", err)
	}
	if b.started.Load() >= 20 {
		t.Errorf("work was not cancelled: %d of 20 functions started", b.started.Load())
	}
}

func TestObservePublishedCodeShaDiffersFromLatest(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	before, _ := observeOne(t, l, "fn")
	if before.PublishedCodeSHA256 == "" || before.PublishedCodeSHA256 != before.CodeSHA256 {
		t.Fatalf("fresh publish: latest %q published %q", before.CodeSHA256, before.PublishedCodeSHA256)
	}
	if _, err := l.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String("fn"), ZipFile: []byte("new code")}); err != nil {
		t.Fatal(err)
	}
	after, err := observeOne(t, l, "fn")
	if err != nil {
		t.Fatal(err)
	}
	if after.PublishedCodeSHA256 != before.PublishedCodeSHA256 || after.CodeSHA256 == after.PublishedCodeSHA256 {
		t.Errorf("code updated but not published: latest %q published %q", after.CodeSHA256, after.PublishedCodeSHA256)
	}
}

func TestObserveProvisionedStatusAndReason(t *testing.T) {
	t.Parallel()
	cases := map[types.ProvisionedConcurrencyStatusEnum]string{
		types.ProvisionedConcurrencyStatusEnumInProgress: "",
		types.ProvisionedConcurrencyStatusEnumReady:      "",
		types.ProvisionedConcurrencyStatusEnumFailed:     "subnet exhausted",
	}
	for st, reason := range cases {
		t.Run(string(st), func(t *testing.T) {
			t.Parallel()
			l, _ := liveFn(t, "fn")
			if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String("fn"), Qualifier: aws.String(aliasLive), ProvisionedConcurrentExecutions: aws.Int32(3)}); err != nil {
				t.Fatal(err)
			}
			if err := l.SetProvisionedStatus("fn", aliasLive, st, reason); err != nil {
				t.Fatal(err)
			}
			got, err := observeOne(t, l, "fn")
			if err != nil {
				t.Fatal(err)
			}
			if got.ProvisionedStatus != string(st) || got.ProvisionedReason != reason {
				t.Errorf("status/reason = %q/%q, want %q/%q", got.ProvisionedStatus, got.ProvisionedReason, st, reason)
			}
		})
	}
	// No config: no status either.
	l, _ := liveFn(t, "none")
	got, _ := observeOne(t, l, "none")
	if got.ProvisionedStatus != "" || got.ProvisionedReason != "" {
		t.Errorf("no provisioned config must carry no status: %+v", got.FunctionSnapshot)
	}
}

func TestObservePublishedArchitectureVPCAndFunctionState(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	h := &hook{Lambda: l}
	h.getFunction = func(in *lambda.GetFunctionInput, out *lambda.GetFunctionOutput, err error) (*lambda.GetFunctionOutput, error) {
		if err != nil {
			return out, err
		}
		cfg := *out.Configuration // never mutate the fake's own state
		if in.Qualifier != nil {
			cfg.Architectures = []types.Architecture{types.ArchitectureArm64}
			cfg.VpcConfig = &types.VpcConfigResponse{SubnetIds: []string{"subnet-b", "subnet-a"}, SecurityGroupIds: []string{"sg-2", "sg-1"}}
		} else {
			cfg.LastUpdateStatus = types.LastUpdateStatusInProgress
		}
		o := *out
		o.Configuration = &cfg
		return &o, nil
	}
	s, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	fs := s.Functions["fn"]
	if !reflect.DeepEqual(fs.Published.Architectures, []string{"arm64"}) {
		t.Errorf("architectures: %v", fs.Published.Architectures)
	}
	if !reflect.DeepEqual(fs.Published.VPCSubnetIDs, []string{"subnet-a", "subnet-b"}) || !reflect.DeepEqual(fs.Published.VPCSecurityGroupIDs, []string{"sg-1", "sg-2"}) {
		t.Errorf("vpc must be sorted: %v %v", fs.Published.VPCSubnetIDs, fs.Published.VPCSecurityGroupIDs)
	}
	if fs.State != "Active" || fs.LastUpdateStatus != "InProgress" {
		t.Errorf("state/lastUpdateStatus = %q/%q", fs.State, fs.LastUpdateStatus)
	}
}

func TestObserveLastUpdateStatusFailed(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	h := &hook{Lambda: l}
	h.getFunction = func(in *lambda.GetFunctionInput, out *lambda.GetFunctionOutput, err error) (*lambda.GetFunctionOutput, error) {
		if err != nil || in.Qualifier != nil {
			return out, err
		}
		cfg := *out.Configuration
		cfg.LastUpdateStatus = types.LastUpdateStatusFailed
		o := *out
		o.Configuration = &cfg
		return &o, nil
	}
	s, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil || s.Functions["fn"].LastUpdateStatus != "Failed" {
		t.Fatalf("got %+v, %v", s.Functions["fn"], err)
	}
}
