package runtime_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// spy records the qualifier of the provisioned concurrency calls and can force
// a status right after a Put, like AWS does when it cannot allocate.
type spy struct {
	awsapi.Lambda
	lam       *fakes.Lambda
	putQuals  []string
	afterPut  func()
	asyncQual []string
}

func (s *spy) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	s.putQuals = append(s.putQuals, aws.ToString(in.Qualifier))
	out, err := s.Lambda.PutProvisionedConcurrencyConfig(ctx, in, o...)
	if err == nil && s.afterPut != nil {
		s.afterPut()
	}
	return out, err
}

func (s *spy) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, o ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	s.asyncQual = append(s.asyncQual, aws.ToString(in.Qualifier))
	return s.Lambda.PutFunctionEventInvokeConfig(ctx, in, o...)
}

func (e *env) withSpy() *spy {
	s := &spy{Lambda: e.lam, lam: e.lam}
	e.steps.Lambda = s
	return s
}

func runOK(t *testing.T, e *env, spec engine.Spec) engine.Result {
	t.Helper()
	res, err := e.engine().Run(t.Context(), spec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != model.StepConfirmed {
		t.Fatalf("status = %s", res.Status)
	}
	return res
}

func verify(t *testing.T, spec engine.Spec) bool {
	t.Helper()
	ok, _, err := spec.Verify(t.Context())
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	return ok
}

// --- reserved concurrency ---------------------------------------------------

func TestReservedConcurrencyIsAppliedAndVerified(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	set := must(e.steps.ReservedConcurrency(fnName, i32(100)))
	if set.Kind != model.StepUpdateUnpublishedField || set.Function != fnName {
		t.Fatalf("spec = %+v", set)
	}
	if verify(t, set) {
		t.Fatal("verify must say not applied before the call")
	}
	runOK(t, e, set)
	if got := e.reserved(); got == nil || *got != 100 {
		t.Fatalf("reserved = %v", got)
	}
	if !verify(t, set) {
		t.Fatal("verify must find the value")
	}
	// Another value is not "applied".
	if verify(t, must(e.steps.ReservedConcurrency(fnName, i32(7)))) {
		t.Fatal("a different value is not the requested one")
	}
	// Zero is a real value (it blocks all invocations), not "remove".
	runOK(t, e, must(e.steps.ReservedConcurrency(fnName, i32(0))))
	if got := e.reserved(); got == nil || *got != 0 {
		t.Fatalf("reserved = %v, want 0", got)
	}
	// nil removes the reservation.
	del := must(e.steps.ReservedConcurrency(fnName, nil))
	if verify(t, del) {
		t.Fatal("the reservation is still there")
	}
	runOK(t, e, del)
	if e.reserved() != nil {
		t.Fatal("reservation must be gone")
	}
	if !verify(t, del) {
		t.Fatal("verify must find it removed")
	}
}

func TestReservedConcurrencyRollbackKeepsTheHigherValue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		previous, deployed *int32
		want               *int32
	}{
		{"deploy raised it", i32(20), i32(100), i32(100)},
		{"deploy lowered it", i32(100), i32(20), i32(100)},
		{"equal", i32(20), i32(20), i32(20)},
		{"zero deployed", i32(5), i32(0), i32(5)},
		{"both zero", i32(0), i32(0), i32(0)},
		// nil is NO LIMIT: the target is never a cap that did not exist, never 0.
		{"previous had no limit, deploy capped it at 20", nil, i32(20), nil},
		{"previous had no limit, deploy set 0 (dead function)", nil, i32(0), nil},
		{"previous capped at 100, deploy lifted the cap", i32(100), nil, nil},
		{"previous capped at 0, deploy lifted the cap", i32(0), nil, nil},
		{"never reserved", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := runtime.ReservedRollbackTarget(tc.previous, tc.deployed)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", deref(got), deref(tc.want))
			}
		})
	}
}

func deref(p *int32) any {
	if p == nil {
		return nil
	}
	return *p
}

// --- provisioned concurrency ------------------------------------------------

func TestProvisionedConcurrencyGoesAgainstTheAliasNotLatest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sp := e.withSpy()
	spec := must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5)))
	runOK(t, e, spec)
	if !reflect.DeepEqual(sp.putQuals, []string{aliasName}) {
		t.Fatalf("qualifiers = %v, want only the alias", sp.putQuals)
	}
	out, err := e.lam.GetProvisionedConcurrencyConfig(t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(fnName), Qualifier: aws.String(aliasName),
	})
	if err != nil || aws.ToInt32(out.RequestedProvisionedConcurrentExecutions) != 5 {
		t.Fatalf("config on the alias: %+v %v", out, err)
	}
	if !verify(t, spec) {
		t.Fatal("verify must find it READY on the alias")
	}
	if _, err := e.steps.ProvisionedConcurrency(fnName, "$LATEST", i32(5)); !errors.Is(err, runtime.ErrInvalid) {
		t.Fatalf("$LATEST must be refused, got %v", err)
	}
	if _, err := e.steps.ProvisionedConcurrency(fnName, "", i32(5)); !errors.Is(err, runtime.ErrInvalid) {
		t.Fatalf("an empty alias must be refused, got %v", err)
	}
	if _, err := e.steps.ProvisionedConcurrency(fnName, aliasName, i32(0)); !errors.Is(err, runtime.ErrInvalid) {
		t.Fatalf("0 is not a valid provisioned value (nil removes), got %v", err)
	}
}

func TestProvisionedConcurrencyWaitsUntilReady(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.lam.SetProvisionedReadyAfter(2)
	res := runOK(t, e, must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5))))
	if e.clock.slept() != 2 {
		t.Fatalf("polls slept %d times, want 2 (IN_PROGRESS twice, then READY)", e.clock.slept())
	}
	if res.Result != `{"status":"READY"}` {
		t.Fatalf("result = %q", res.Result)
	}
	if got := e.step(1).Result; got != `{"status":"READY"}` {
		t.Fatalf("stored result = %q", got)
	}
}

func TestProvisionedConcurrencyFailedStatusFailsTheStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sp := e.withSpy()
	sp.afterPut = func() {
		if err := e.lam.SetProvisionedStatus(fnName, aliasName, lambdatypes.ProvisionedConcurrencyStatusEnumFailed, "account limit"); err != nil {
			t.Error(err)
		}
	}
	spec := must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5)))
	_, err := e.engine().Run(t.Context(), spec)
	var sf *engine.StepFailedError
	if !errors.As(err, &sf) || !errors.Is(err, runtime.ErrProvisionedFailed) {
		t.Fatalf("err = %v, want a FAILED step wrapping ErrProvisionedFailed", err)
	}
	if got := e.step(1).Status; got != model.StepFailed {
		t.Fatalf("status = %s", got)
	}
	if verify(t, spec) {
		t.Fatal("a FAILED configuration is not the requested change")
	}
}

func TestProvisionedConcurrencyTimeoutFailsTheStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.lam.SetProvisionedReadyAfter(1000)
	spec := must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5)))
	_, err := e.engine().Run(t.Context(), spec)
	if !errors.Is(err, runtime.ErrProvisionedTimeout) {
		t.Fatalf("err = %v", err)
	}
	if got := e.step(1).Status; got != model.StepFailed {
		t.Fatalf("a timeout is a rollback, not UNKNOWN: status = %s", got)
	}
	if got := e.clock.slept(); got != 12 { // 60 s window, 5 s interval
		t.Fatalf("slept %d times, want 12", got)
	}
}

func TestProvisionedConcurrencyRemoval(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	runOK(t, e, must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5))))
	del := must(e.steps.ProvisionedConcurrency(fnName, aliasName, nil))
	if verify(t, del) {
		t.Fatal("the config is still there")
	}
	runOK(t, e, del)
	if n := e.lam.ProvisionedConfigCount(fnName); n != 0 {
		t.Fatalf("configs = %d", n)
	}
	if !verify(t, del) {
		t.Fatal("verify must find it removed")
	}
	// Removing what is not there is already the desired state: a repeat after a
	// throttle must not fail the step.
	runOK(t, e, del)
}

// --- asynchronous invocation -------------------------------------------------

func TestAsyncInvokeIsAppliedToTheAliasAndVerified(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sp := e.withSpy()
	cfg := map[string]string{
		runtime.AsyncMaxRetryAttempts: "1", runtime.AsyncMaxEventAgeSeconds: "3600",
		runtime.AsyncOnFailure: "arn:aws:sqs:us-east-1:123456789012:dlq",
	}
	spec := must(e.steps.AsyncInvoke(fnName, aliasName, cfg))
	if verify(t, spec) {
		t.Fatal("nothing applied yet")
	}
	runOK(t, e, spec)
	if !reflect.DeepEqual(sp.asyncQual, []string{aliasName}) {
		t.Fatalf("qualifiers = %v", sp.asyncQual)
	}
	out, err := e.lam.GetFunctionEventInvokeConfig(t.Context(), &lambda.GetFunctionEventInvokeConfigInput{
		FunctionName: aws.String(fnName), Qualifier: aws.String(aliasName),
	})
	if err != nil || aws.ToInt32(out.MaximumRetryAttempts) != 1 || aws.ToInt32(out.MaximumEventAgeInSeconds) != 3600 ||
		aws.ToString(out.DestinationConfig.OnFailure.Destination) != cfg[runtime.AsyncOnFailure] || out.DestinationConfig.OnSuccess != nil {
		t.Fatalf("config = %+v %v", out, err)
	}
	if !verify(t, spec) {
		t.Fatal("verify must find it")
	}
	// A different value is not applied.
	other := must(e.steps.AsyncInvoke(fnName, aliasName, map[string]string{runtime.AsyncMaxRetryAttempts: "0"}))
	if verify(t, other) {
		t.Fatal("a different config is not the requested one")
	}
	// Replacing it drops the fields that are no longer wanted.
	runOK(t, e, other)
	out, _ = e.lam.GetFunctionEventInvokeConfig(t.Context(), &lambda.GetFunctionEventInvokeConfigInput{
		FunctionName: aws.String(fnName), Qualifier: aws.String(aliasName),
	})
	if out.MaximumEventAgeInSeconds != nil || out.DestinationConfig != nil && out.DestinationConfig.OnFailure != nil {
		t.Fatalf("the replaced config kept old fields: %+v", out)
	}
	if !verify(t, other) {
		t.Fatal("verify must find the replacement")
	}
}

func TestAsyncInvokeRemoval(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	runOK(t, e, must(e.steps.AsyncInvoke(fnName, aliasName, map[string]string{runtime.AsyncMaxRetryAttempts: "2"})))
	for _, empty := range []map[string]string{nil, {}} {
		del := must(e.steps.AsyncInvoke(fnName, aliasName, empty))
		runOK(t, e, del)
		if !verify(t, del) {
			t.Fatal("verify must find it removed")
		}
	}
	// Repeating the removal is fine: nothing there is the desired state.
	e2 := newEnv(t)
	runOK(t, e2, must(e2.steps.AsyncInvoke(fnName, aliasName, nil)))
	// A function that does not exist is a real error, not "already removed".
	gone := must(e2.steps.AsyncInvoke("no-such-fn", aliasName, nil))
	if _, err := e2.engine().Run(t.Context(), gone); err == nil {
		t.Fatal("a missing function must fail the step")
	}
}

func TestAsyncInvokeRejectsBadInput(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for name, tc := range map[string]struct {
		alias string
		cfg   map[string]string
	}{
		"unknown key":       {aliasName, map[string]string{"bogus": "1"}},
		"not a number":      {aliasName, map[string]string{runtime.AsyncMaxRetryAttempts: "x"}},
		"negative":          {aliasName, map[string]string{runtime.AsyncMaxEventAgeSeconds: "-1"}},
		"empty destination": {aliasName, map[string]string{runtime.AsyncOnSuccess: ""}},
		"latest":            {"$LATEST", map[string]string{runtime.AsyncMaxRetryAttempts: "1"}},
		"no alias":          {"", map[string]string{runtime.AsyncMaxRetryAttempts: "1"}},
	} {
		if _, err := e.steps.AsyncInvoke(fnName, tc.alias, tc.cfg); !errors.Is(err, runtime.ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// --- tags -------------------------------------------------------------------

func TestTagsAreAppliedAndRemovedAndVerified(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	arn := fakes.FunctionARN(fnName)
	if _, err := e.lam.TagResource(t.Context(), &lambda.TagResourceInput{
		Resource: aws.String(arn), Tags: map[string]string{"stale": "1", "keep": "x", "team": "old"},
	}); err != nil {
		t.Fatal(err)
	}
	specs, err := e.steps.TagSteps(arn, map[string]string{"team": "payments", "env": "dev"}, []string{"stale"})
	if err != nil || len(specs) != 2 {
		t.Fatalf("TagSteps = %d specs, %v; want set then remove", len(specs), err)
	}
	set, rm := specs[0], specs[1]
	if verify(t, set) || verify(t, rm) {
		t.Fatal("nothing applied yet")
	}
	en := e.engine()
	for _, sp := range specs {
		if res, err := en.Run(t.Context(), sp); err != nil || res.Status != model.StepConfirmed {
			t.Fatalf("run: %+v %v", res, err)
		}
	}
	want := map[string]string{"team": "payments", "env": "dev", "keep": "x"}
	if got := e.tags(); !reflect.DeepEqual(got, want) {
		t.Fatalf("tags = %v, want %v", got, want)
	}
	if !verify(t, set) || !verify(t, rm) {
		t.Fatal("verify must find them")
	}
	// A wanted tag with another value is not applied.
	if _, err := e.lam.TagResource(t.Context(), &lambda.TagResourceInput{Resource: aws.String(arn), Tags: map[string]string{"team": "other"}}); err != nil {
		t.Fatal(err)
	}
	if verify(t, set) {
		t.Fatal("a changed value is not applied")
	}
	// A removed tag that came back is not applied.
	if _, err := e.lam.TagResource(t.Context(), &lambda.TagResourceInput{Resource: aws.String(arn), Tags: map[string]string{"stale": "1"}}); err != nil {
		t.Fatal(err)
	}
	if verify(t, rm) {
		t.Fatal("a tag to remove is still there")
	}
	// Removing a tag that is not there is not an error.
	runOK(t, e, must(e.steps.TagsRemove(arn, []string{"never-existed"})))
	// Only additions.
	runOK(t, e, must(e.steps.TagsSet(arn, map[string]string{"a": "b"})))
	if e.tags()["a"] != "b" {
		t.Fatal("a must be set")
	}
}

func TestTagStepsOrderAndSplit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	arn := fakes.FunctionARN(fnName)
	only, err := e.steps.TagSteps(arn, map[string]string{"a": "1"}, nil)
	if err != nil || len(only) != 1 || only[0].Desired != `{"field":"tags_set","function":"svc-dev-handler","set":{"a":"1"}}` {
		t.Fatalf("set only: %+v %v", only, err)
	}
	only, err = e.steps.TagSteps(arn, nil, []string{"z"})
	if err != nil || len(only) != 1 || only[0].Desired != `{"field":"tags_remove","function":"svc-dev-handler","remove":["z"]}` {
		t.Fatalf("remove only: %+v %v", only, err)
	}
}

func TestTagsRejectBadInput(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	arn := fakes.FunctionARN(fnName)
	for name, tc := range map[string]struct {
		arn    string
		set    map[string]string
		remove []string
	}{
		"nothing to do":      {arn, nil, nil},
		"empty arn":          {"", map[string]string{"a": "b"}, nil},
		"empty key":          {arn, map[string]string{"": "b"}, nil},
		"empty remove key":   {arn, nil, []string{""}},
		"set and remove key": {arn, map[string]string{"a": "b"}, []string{"a"}},
		"aws reserved":       {arn, map[string]string{"aws:thing": "b"}, nil},
	} {
		if _, err := e.steps.TagSteps(tc.arn, tc.set, tc.remove); !errors.Is(err, runtime.ErrInvalid) {
			t.Errorf("TagSteps %s: err = %v", name, err)
		}
	}
	if _, err := e.steps.TagsSet(arn, nil); !errors.Is(err, runtime.ErrInvalid) {
		t.Errorf("TagsSet empty: %v", err)
	}
	if _, err := e.steps.TagsRemove(arn, nil); !errors.Is(err, runtime.ErrInvalid) {
		t.Errorf("TagsRemove empty: %v", err)
	}
	if _, err := e.steps.TagsRemove("", []string{"a"}); !errors.Is(err, runtime.ErrInvalid) {
		t.Errorf("TagsRemove no arn: %v", err)
	}
}

// --- common behavior --------------------------------------------------------

// A lost response is resolved by reading AWS: the change is there, so the step is
// CONFIRMED without sending the call again.
func TestLostResponseIsResolvedByVerifyForEveryField(t *testing.T) {
	t.Parallel()
	arn := fakes.FunctionARN(fnName)
	for _, tc := range []struct {
		name   string
		method string
		build  func(*env) (engine.Spec, error)
	}{
		{"reserved", "PutFunctionConcurrency", func(e *env) (engine.Spec, error) { return e.steps.ReservedConcurrency(fnName, i32(9)) }},
		{"reserved delete", "DeleteFunctionConcurrency", func(e *env) (engine.Spec, error) { return e.steps.ReservedConcurrency(fnName, nil) }},
		{"provisioned", "PutProvisionedConcurrencyConfig", func(e *env) (engine.Spec, error) {
			return e.steps.ProvisionedConcurrency(fnName, aliasName, i32(3))
		}},
		{"async", "PutFunctionEventInvokeConfig", func(e *env) (engine.Spec, error) {
			return e.steps.AsyncInvoke(fnName, aliasName, map[string]string{runtime.AsyncMaxRetryAttempts: "1"})
		}},
		{"tags set", "TagResource", func(e *env) (engine.Spec, error) { return e.steps.TagsSet(arn, map[string]string{"a": "b"}) }},
		{"tags remove", "UntagResource", func(e *env) (engine.Spec, error) { return e.steps.TagsRemove(arn, []string{"gone"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			spec := must(tc.build(e))
			e.lam.LoseResponse(tc.method, 1)
			res := runOK(t, e, spec)
			if !res.AlreadyApplied {
				t.Fatal("verify must have found the change already applied")
			}
			if n := e.lam.CallCount(tc.method); n != 1 {
				t.Fatalf("%s called %d times, the call must not be repeated", tc.method, n)
			}
		})
	}
}

// An ambiguous failure after which AWS does not have the change closes FAILED,
// never CONFIRMED.
func TestAmbiguousFailureWithoutTheChangeIsFailed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.lam.RejectNext("PutFunctionConcurrency", &lambdatypes.ServiceException{Message: aws.String("boom")})
	_, err := e.engine().Run(t.Context(), must(e.steps.ReservedConcurrency(fnName, i32(9))))
	if !errors.Is(err, engine.ErrNotApplied) {
		t.Fatalf("err = %v", err)
	}
	if got := e.step(1).Status; got != model.StepFailed {
		t.Fatalf("status = %s", got)
	}
}

// Throttling is retried by the engine: the call must be safe to repeat.
func TestThrottledCallsAreRetried(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for range 2 {
		e.lam.RejectNext("TagResource", &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded")})
	}
	res := runOK(t, e, must(e.steps.TagsSet(fakes.FunctionARN(fnName), map[string]string{"a": "b"})))
	if res.Attempts != 3 || res.ThrottledCount != 2 {
		t.Fatalf("result = %+v", res)
	}
	if e.tags()["a"] != "b" {
		t.Fatal("tag not applied")
	}
}

// Desired is canonical JSON (sorted keys, no spaces) so X2 and resume compare it.
func TestDesiredIsCanonicalJSON(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	arn := fakes.FunctionARN(fnName)
	for name, tc := range map[string]struct {
		build func() (engine.Spec, error)
		want  string
	}{
		"reserved":    {func() (engine.Spec, error) { return e.steps.ReservedConcurrency(fnName, i32(100)) }, `{"field":"reserved_concurrency","function":"svc-dev-handler","value":100}`},
		"reserved rm": {func() (engine.Spec, error) { return e.steps.ReservedConcurrency(fnName, nil) }, `{"field":"reserved_concurrency","function":"svc-dev-handler","value":null}`},
		"provisioned": {func() (engine.Spec, error) { return e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5)) }, `{"alias":"live","field":"provisioned_concurrency","function":"svc-dev-handler","value":5}`},
		"async": {func() (engine.Spec, error) {
			return e.steps.AsyncInvoke(fnName, aliasName, map[string]string{runtime.AsyncMaxRetryAttempts: "1", runtime.AsyncOnFailure: "arn:x"})
		}, `{"alias":"live","config":{"maxRetryAttempts":"1","onFailure":"arn:x"},"field":"async_invoke","function":"svc-dev-handler"}`},
		"tags set": {func() (engine.Spec, error) {
			return e.steps.TagsSet(arn, map[string]string{"b": "2", "a": "1"})
		}, `{"field":"tags_set","function":"svc-dev-handler","set":{"a":"1","b":"2"}}`},
		"tags remove": {func() (engine.Spec, error) {
			return e.steps.TagsRemove(arn, []string{"z", "y", "z"})
		}, `{"field":"tags_remove","function":"svc-dev-handler","remove":["y","z"]}`},
	} {
		spec, err := tc.build()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if spec.Desired != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", name, spec.Desired, tc.want)
		}
	}
}

// Steps never run without the lease guard: the engine calls Guard before Call
// and these specs add no AWS write outside Call.
func TestSpecsDoNotTouchAWSUntilCalled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_ = must(e.steps.ReservedConcurrency(fnName, i32(1)))
	_ = must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(1)))
	_ = must(e.steps.AsyncInvoke(fnName, aliasName, map[string]string{runtime.AsyncMaxRetryAttempts: "1"}))
	_ = must(e.steps.TagsSet(fakes.FunctionARN(fnName), map[string]string{"a": "b"}))
	for _, m := range []string{
		"PutFunctionConcurrency", "DeleteFunctionConcurrency", "PutProvisionedConcurrencyConfig", "DeleteProvisionedConcurrencyConfig",
		"PutFunctionEventInvokeConfig", "DeleteFunctionEventInvokeConfig", "TagResource", "UntagResource",
	} {
		if n := e.lam.CallCount(m); n != 0 {
			t.Errorf("%s called %d times while building specs", m, n)
		}
	}
}

// --- telemetry --------------------------------------------------------------

func TestStepSpansCarryTheLambdaAttributes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.lam.SetProvisionedReadyAfter(2)
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy, Service: "svc", Stage: "dev", OpID: opID}, "")
	en := e.engine()
	arn := fakes.FunctionARN(fnName)
	for _, spec := range []engine.Spec{
		must(e.steps.ReservedConcurrency(fnName, i32(100))),
		must(e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5))),
		must(e.steps.AsyncInvoke(fnName, aliasName, map[string]string{runtime.AsyncOnFailure: "arn:aws:sqs:us-east-1:1:" + secret})),
		must(e.steps.TagsSet(arn, map[string]string{"owner": secret})),
	} {
		if _, err := en.Run(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	endRun(nil)

	run := rec.One(t, telemetry.SpanRun)
	steps := rec.Named(telemetry.SpanStep)
	if len(steps) != 4 {
		t.Fatalf("steps = %d", len(steps))
	}
	for _, s := range steps {
		if s.ParentID != run.SpanID {
			t.Fatalf("recovery.step must hang from recovery.run: %+v", s)
		}
		s.RequireAttr(t, "step.kind", "UPDATE_UNPUBLISHED_FIELD")
		s.RequireAttr(t, "step.function", fnName)
		s.RequireAttr(t, "step.status", "CONFIRMED")
	}
	steps[0].RequireAttr(t, "lambda.reserved.requested", 100)
	steps[0].RequireNoAttr(t, "lambda.provisioned.requested")
	steps[1].RequireAttr(t, "lambda.provisioned.requested", 5)
	steps[1].RequireAttr(t, "step.wait.polls", 3)
	steps[1].RequireAttr(t, "step.wait_ms", 10000)
	for _, s := range []telemetrytest.Span{steps[2], steps[3]} {
		s.RequireNoAttr(t, "lambda.reserved.requested")
		s.RequireNoAttr(t, "lambda.provisioned.requested")
		s.RequireNoAttr(t, "step.wait_ms")
	}
	waits := rec.Children(steps[1])
	var sawWait bool
	for _, c := range waits {
		if c.Name == telemetry.SpanStepWait.String() {
			sawWait = true
		}
	}
	if !sawWait {
		t.Fatal("the provisioned step must open recovery.step.wait")
	}
	telemetrytest.AssertNoValue(t, rec, secret)
}

func TestFailedStepsEndWithTheErrorClass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(*env, *spy)
		build func(*env) (engine.Spec, error)
		class string
	}{
		{"validation", func(e *env, _ *spy) {
			e.lam.RejectNext("PutFunctionConcurrency", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad " + secret)})
		}, func(e *env) (engine.Spec, error) { return e.steps.ReservedConcurrency(fnName, i32(1)) }, telemetry.ClassValidation},
		{"not found", func(e *env, _ *spy) {}, func(e *env) (engine.Spec, error) {
			return e.steps.TagsSet(fakes.FunctionARN("ghost"), map[string]string{"a": "b"})
		}, telemetry.ClassNotFound},
		{"provisioned failed", func(e *env, s *spy) {
			s.afterPut = func() {
				_ = e.lam.SetProvisionedStatus(fnName, aliasName, lambdatypes.ProvisionedConcurrencyStatusEnumFailed, "limit")
			}
		}, func(e *env) (engine.Spec, error) { return e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5)) }, telemetry.ClassValidation},
		{"provisioned timeout", func(e *env, _ *spy) { e.lam.SetProvisionedReadyAfter(1000) },
			func(e *env) (engine.Spec, error) { return e.steps.ProvisionedConcurrency(fnName, aliasName, i32(5)) }, telemetry.ClassValidation},
		{"throttle exhausted", func(e *env, _ *spy) {
			for range engine.DefaultThrottleAttempts { // every attempt of the policy is throttled
				e.lam.RejectNext("PutFunctionEventInvokeConfig", &lambdatypes.TooManyRequestsException{})
			}
		}, func(e *env) (engine.Spec, error) {
			return e.steps.AsyncInvoke(fnName, aliasName, map[string]string{runtime.AsyncMaxRetryAttempts: "1"})
		}, telemetry.ClassThrottle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			sp := e.withSpy()
			tc.setup(e, sp)
			rec, ctx := telemetrytest.NewRecorder(t)
			spec := must(tc.build(e))
			if _, err := e.engine().Run(ctx, spec); err == nil {
				t.Fatal("want an error")
			}
			step := rec.One(t, telemetry.SpanStep)
			step.RequireError(t, tc.class)
			step.RequireAttr(t, "step.status", "FAILED")
		})
	}
}

// The verify of a step opens recovery.step.verify and reports verify.already_applied.
func TestVerifyEventWhenTheChangeIsAlreadyThere(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rec, ctx := telemetrytest.NewRecorder(t)
	e.lam.LoseResponse("PutFunctionConcurrency", 1)
	if _, err := e.engine().Run(ctx, must(e.steps.ReservedConcurrency(fnName, i32(9)))); err != nil {
		t.Fatal(err)
	}
	step := rec.One(t, telemetry.SpanStep)
	step.RequireAttr(t, "step.already_applied", true)
	var v telemetrytest.Span
	for _, c := range rec.Children(step) {
		if c.Name == telemetry.SpanStepVerify.String() {
			v = c
		}
	}
	if v.Name == "" {
		t.Fatal("no recovery.step.verify span")
	}
	if len(v.EventsNamed(telemetry.EventVerifyAlreadyDone)) != 1 {
		t.Fatal("verify.already_applied event missing")
	}
}
