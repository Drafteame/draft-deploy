package fakes_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

func withAlias(t *testing.T, l *fakes.Lambda) {
	t.Helper()
	publish(t, l)
	if _, err := l.CreateAlias(t.Context(), &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("1")}); err != nil {
		t.Fatal(err)
	}
}

func TestLambdaPublishVersionChecksCodeSha256(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	sha := latest(t, l).CodeSha256
	_, err := l.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(fn), CodeSha256: aws.String("other")})
	if !isType[*types.InvalidParameterValueException](err) {
		t.Fatalf("mismatching CodeSha256 err = %v", err)
	}
	vs, _ := l.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn)})
	if len(vs.Versions) != 1 {
		t.Fatal("a rejected publish created a version")
	}
	out, err := l.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(fn), CodeSha256: sha})
	if err != nil || aws.ToString(out.Version) != "1" {
		t.Fatalf("matching CodeSha256: %+v, %v", out, err)
	}
}

func provStatus(t *testing.T, l *fakes.Lambda, q string) *lambda.GetProvisionedConcurrencyConfigOutput {
	t.Helper()
	out, err := l.GetProvisionedConcurrencyConfig(t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String(q)})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func putProv(t *testing.T, l *fakes.Lambda, n int32) *lambda.PutProvisionedConcurrencyConfigOutput {
	t.Helper()
	out, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(n)})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLambdaProvisionedReadyAfterNReads(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	l.SetProvisionedReadyAfter(2)
	if out := putProv(t, l, 3); out.Status != types.ProvisionedConcurrencyStatusEnumInProgress {
		t.Fatalf("put status = %s", out.Status)
	}
	for i := range 2 {
		g := provStatus(t, l, "live")
		if g.Status != types.ProvisionedConcurrencyStatusEnumInProgress || aws.ToInt32(g.AllocatedProvisionedConcurrentExecutions) != 0 || aws.ToInt32(g.RequestedProvisionedConcurrentExecutions) != 3 {
			t.Fatalf("read %d = %+v", i, g)
		}
	}
	g := provStatus(t, l, "live")
	if g.Status != types.ProvisionedConcurrencyStatusEnumReady || aws.ToInt32(g.AllocatedProvisionedConcurrentExecutions) != 3 || aws.ToInt32(g.AvailableProvisionedConcurrentExecutions) != 3 {
		t.Fatalf("third read = %+v", g)
	}
}

func TestLambdaProvisionedSetStatus(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	if err := l.SetProvisionedStatus(fn, "live", types.ProvisionedConcurrencyStatusEnumFailed, "no capacity"); !isType[*types.ProvisionedConcurrencyConfigNotFoundException](err) {
		t.Fatalf("set on missing config err = %v", err)
	}
	putProv(t, l, 3)
	if err := l.SetProvisionedStatus(fn, "live", types.ProvisionedConcurrencyStatusEnumFailed, "no capacity"); err != nil {
		t.Fatal(err)
	}
	g := provStatus(t, l, "live")
	if g.Status != types.ProvisionedConcurrencyStatusEnumFailed || aws.ToString(g.StatusReason) != "no capacity" || aws.ToInt32(g.AllocatedProvisionedConcurrentExecutions) != 0 {
		t.Fatalf("failed status = %+v", g)
	}
	// A FAILED status is sticky: reading does not move it.
	if g := provStatus(t, l, "live"); g.Status != types.ProvisionedConcurrencyStatusEnumFailed {
		t.Fatalf("second read = %s", g.Status)
	}
	// A new Put starts over.
	putProv(t, l, 4)
	if g := provStatus(t, l, "live"); g.Status != types.ProvisionedConcurrencyStatusEnumReady || aws.ToInt32(g.AllocatedProvisionedConcurrentExecutions) != 4 {
		t.Fatalf("after re-put = %+v", g)
	}
}

func TestLambdaDeletingVersionClearsItsProvisionedConfig(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	publish(t, l)
	if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("1"), ProvisionedConcurrentExecutions: aws.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(fn), Qualifier: aws.String("1")}); err != nil {
		t.Fatal(err)
	}
	// Version numbers are never reused: the next publish is 2, and nothing leaks into it.
	if _, err := setMemory(t, l, 256, nil); err != nil {
		t.Fatal(err)
	}
	publish(t, l)
	_, err := l.GetProvisionedConcurrencyConfig(t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("1")})
	if !isType[*types.ResourceNotFoundException](err) && !isType[*types.ProvisionedConcurrencyConfigNotFoundException](err) {
		t.Fatalf("config of deleted version err = %v", err)
	}
	if n := l.ProvisionedConfigCount(fn); n != 0 {
		t.Fatalf("%d provisioned configs left after deleting the version", n)
	}
}

func TestLambdaAliasRoutingIntegrity(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	publish(t, l)
	if _, err := setMemory(t, l, 256, nil); err != nil {
		t.Fatal(err)
	}
	publish(t, l)
	weights := func(m map[string]float64) *types.AliasRoutingConfiguration {
		return &types.AliasRoutingConfiguration{AdditionalVersionWeights: m}
	}
	_, err := l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("a"), FunctionVersion: aws.String("1"), RoutingConfig: weights(map[string]float64{"1": 0.1})})
	if !isType[*types.InvalidParameterValueException](err) {
		t.Fatalf("weight on the primary version err = %v", err)
	}
	_, err = l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("a"), FunctionVersion: aws.String("$LATEST"), RoutingConfig: weights(map[string]float64{"2": 0.1})})
	if !isType[*types.InvalidParameterValueException](err) {
		t.Fatalf("routing on an alias to $LATEST err = %v", err)
	}
	if _, err := l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("1"), RoutingConfig: weights(map[string]float64{"2": 0.1})}); err != nil {
		t.Fatal(err)
	}
	// Moving the primary onto the weighted version is rejected.
	_, err = l.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("2")})
	if !isType[*types.InvalidParameterValueException](err) {
		t.Fatalf("primary onto weighted version err = %v", err)
	}
	// Pointing the alias to $LATEST while it still routes is rejected; clearing both is fine.
	_, err = l.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("$LATEST")})
	if !isType[*types.InvalidParameterValueException](err) {
		t.Fatalf("$LATEST with routing err = %v", err)
	}
	_, err = l.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), RoutingConfig: weights(map[string]float64{"1": 0.5})})
	if !isType[*types.InvalidParameterValueException](err) {
		t.Fatalf("update weight on primary err = %v", err)
	}
	if _, err := l.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("2"), RoutingConfig: weights(nil)}); err != nil {
		t.Fatalf("moving the primary and clearing routing together: %v", err)
	}
}

func TestLambdaDeleteFunctionRejectsLatestAndAliasQualifier(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	for _, q := range []string{"$LATEST", "live"} {
		_, err := l.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(fn), Qualifier: aws.String(q)})
		if !isType[*types.InvalidParameterValueException](err) {
			t.Fatalf("qualifier %s err = %v", q, err)
		}
	}
	if _, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fn)}); err != nil {
		t.Fatal("a rejected delete removed the function")
	}
}

func TestLambdaInvokeDefaultAndHandler(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	out, err := l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn), Qualifier: aws.String("live"), Payload: []byte(`{"healthcheck":true}`)})
	if err != nil || out.StatusCode != 200 || string(out.Payload) != "null" || aws.ToString(out.ExecutedVersion) != "1" || out.FunctionError != nil {
		t.Fatalf("default invoke = %+v, %v", out, err)
	}
	var gotVersion string
	var gotPayload []byte
	l.SetInvokeHandler(fn, "live", func(v string, p []byte) (fakes.InvokeResult, error) {
		gotVersion, gotPayload = v, p
		return fakes.InvokeResult{Payload: []byte(`{"ok":true}`)}, nil
	})
	out, err = l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn), Qualifier: aws.String("live"), Payload: []byte("ping")})
	if err != nil || string(out.Payload) != `{"ok":true}` || out.StatusCode != 200 || gotVersion != "1" || string(gotPayload) != "ping" {
		t.Fatalf("handler invoke = %+v, %v (version %q payload %q)", out, err, gotVersion, gotPayload)
	}
	if l.CallCount("Invoke") != 2 {
		t.Fatalf("Invoke count = %d", l.CallCount("Invoke"))
	}
	inv := l.Invocations(fn)
	if len(inv) != 2 || inv[1].Qualifier != "live" || inv[1].Version != "1" || string(inv[1].Payload) != "ping" {
		t.Fatalf("invocations = %+v", inv)
	}
}

func TestLambdaInvokeFunctionErrorAndInvocationError(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	l.SetInvokeHandler(fn, "", func(string, []byte) (fakes.InvokeResult, error) {
		return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"boom"}`)}, nil
	})
	out, err := l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn)})
	if err != nil || out.StatusCode != 200 || aws.ToString(out.FunctionError) != "Unhandled" || aws.ToString(out.ExecutedVersion) != "$LATEST" {
		t.Fatalf("function error invoke = %+v, %v", out, err)
	}
	boom := errors.New("timeout")
	l.SetInvokeHandler(fn, "", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, boom })
	if _, err := l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn)}); !errors.Is(err, boom) {
		t.Fatalf("invocation error = %v", err)
	}
	out, _ = func() (*lambda.InvokeOutput, error) {
		l.SetInvokeHandler(fn, "", func(string, []byte) (fakes.InvokeResult, error) {
			return fakes.InvokeResult{StatusCode: 202}, nil
		})
		return l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn)})
	}()
	if out.StatusCode != 202 {
		t.Fatalf("custom StatusCode = %d", out.StatusCode)
	}
}

func TestLambdaInvokeHandlerLookupOrder(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	res := func(s string) fakes.InvokeHandler {
		return func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{Payload: []byte(s)}, nil }
	}
	l.SetInvokeHandler(fn, "", res("default"))
	l.SetInvokeHandler(fn, "1", res("version"))
	call := func(q string) string {
		in := &lambda.InvokeInput{FunctionName: aws.String(fn)}
		if q != "" {
			in.Qualifier = aws.String(q)
		}
		out, err := l.Invoke(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		return string(out.Payload)
	}
	if got := call("live"); got != "version" {
		t.Fatalf("alias resolved to v1: %q, want the version handler", got)
	}
	if got := call(""); got != "default" {
		t.Fatalf("unqualified: %q", got)
	}
	l.SetInvokeHandler(fn, "live", res("alias"))
	if got := call("live"); got != "alias" {
		t.Fatalf("alias handler: %q", got)
	}
}

func TestLambdaInvokeRoutesThroughAliasWeights(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	publish(t, l)
	if _, err := setMemory(t, l, 256, nil); err != nil {
		t.Fatal(err)
	}
	publish(t, l)
	if _, err := l.CreateAlias(t.Context(), &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("1"),
		RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"2": 0.25}}}); err != nil {
		t.Fatal(err)
	}
	roll := 0.1
	l.SetRoller(func() float64 { return roll })
	exec := func() string {
		out, err := l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn), Qualifier: aws.String("live")})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(out.ExecutedVersion)
	}
	if got := exec(); got != "2" {
		t.Fatalf("roll 0.1 -> %s", got)
	}
	roll = 0.9
	if got := exec(); got != "1" {
		t.Fatalf("roll 0.9 -> %s", got)
	}
}

func TestLambdaInvokeTypesAndMissing(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	called := false
	l.SetInvokeHandler(fn, "", func(string, []byte) (fakes.InvokeResult, error) { called = true; return fakes.InvokeResult{}, nil })
	out, err := l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn), InvocationType: types.InvocationTypeDryRun})
	if err != nil || out.StatusCode != 204 || called {
		t.Fatalf("dry run = %+v, %v, called %v", out, err, called)
	}
	out, err = l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn), InvocationType: types.InvocationTypeEvent})
	if err != nil || out.StatusCode != 202 {
		t.Fatalf("event = %+v, %v", out, err)
	}
	if _, err := l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String("nope")}); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("missing function err = %v", err)
	}
	if _, err := l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn), Qualifier: aws.String("7")}); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("missing version err = %v", err)
	}
}

func TestLambdaInvokeRejectAndLoseResponse(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	runs := 0
	l.SetInvokeHandler(fn, "", func(string, []byte) (fakes.InvokeResult, error) { runs++; return fakes.InvokeResult{}, nil })
	boom := errors.New("throttled")
	l.RejectNext("Invoke", boom)
	if _, err := l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn)}); !errors.Is(err, boom) || runs != 0 {
		t.Fatalf("reject: err %v runs %d", err, runs)
	}
	l.LoseResponse("Invoke", 1)
	out, err := l.Invoke(t.Context(), &lambda.InvokeInput{FunctionName: aws.String(fn)})
	if !errors.Is(err, fakes.ErrResponseLost) || out != nil || runs != 1 {
		t.Fatalf("lose: out %v err %v runs %d (the handler must have run)", out, err, runs)
	}
}

func TestLambdaLostResponseOnAllFifteenWriters(t *testing.T) {
	t.Parallel()
	f := aws.String(fn)
	arn := aws.String(fakes.FunctionARN(fn))
	live := aws.String("live")
	type tc struct {
		name    string
		setup   func(t *testing.T, l *fakes.Lambda)
		call    func(l *fakes.Lambda) error
		applied func(t *testing.T, l *fakes.Lambda) bool
	}
	ctx := t.Context
	none := func(*testing.T, *fakes.Lambda) {}
	cases := []tc{
		{"CreateFunction", none,
			func(l *fakes.Lambda) error {
				_, err := l.CreateFunction(ctx(), &lambda.CreateFunctionInput{FunctionName: aws.String("other")})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				_, err := l.GetFunction(ctx(), &lambda.GetFunctionInput{FunctionName: aws.String("other")})
				return err == nil
			}},
		{"DeleteFunction", none,
			func(l *fakes.Lambda) error {
				_, err := l.DeleteFunction(ctx(), &lambda.DeleteFunctionInput{FunctionName: f})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				_, err := l.GetFunction(ctx(), &lambda.GetFunctionInput{FunctionName: f})
				return err != nil
			}},
		{"UpdateFunctionCode", none,
			func(l *fakes.Lambda) error {
				_, err := l.UpdateFunctionCode(ctx(), &lambda.UpdateFunctionCodeInput{FunctionName: f, ZipFile: []byte("z")})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				return aws.ToString(latest(t, l).CodeSha256) != aws.ToString(latest(t, newLambda(t)).CodeSha256)
			}},
		{"UpdateFunctionConfiguration", none,
			func(l *fakes.Lambda) error {
				_, err := l.UpdateFunctionConfiguration(ctx(), &lambda.UpdateFunctionConfigurationInput{FunctionName: f, MemorySize: aws.Int32(512)})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool { return aws.ToInt32(latest(t, l).MemorySize) == 512 }},
		{"PublishVersion", none,
			func(l *fakes.Lambda) error {
				_, err := l.PublishVersion(ctx(), &lambda.PublishVersionInput{FunctionName: f})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				vs, _ := l.ListVersionsByFunction(ctx(), &lambda.ListVersionsByFunctionInput{FunctionName: f})
				return len(vs.Versions) == 2
			}},
		{"CreateAlias", func(t *testing.T, l *fakes.Lambda) { publish(t, l) },
			func(l *fakes.Lambda) error {
				_, err := l.CreateAlias(ctx(), &lambda.CreateAliasInput{FunctionName: f, Name: live, FunctionVersion: aws.String("1")})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				_, err := l.GetAlias(ctx(), &lambda.GetAliasInput{FunctionName: f, Name: live})
				return err == nil
			}},
		{"UpdateAlias", func(t *testing.T, l *fakes.Lambda) {
			withAlias(t, l)
			if _, err := setMemory(t, l, 256, nil); err != nil {
				t.Fatal(err)
			}
			publish(t, l)
		},
			func(l *fakes.Lambda) error {
				_, err := l.UpdateAlias(ctx(), &lambda.UpdateAliasInput{FunctionName: f, Name: live, FunctionVersion: aws.String("2")})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				a, _ := l.GetAlias(ctx(), &lambda.GetAliasInput{FunctionName: f, Name: live})
				return aws.ToString(a.FunctionVersion) == "2"
			}},
		{"PutFunctionConcurrency", none,
			func(l *fakes.Lambda) error {
				_, err := l.PutFunctionConcurrency(ctx(), &lambda.PutFunctionConcurrencyInput{FunctionName: f, ReservedConcurrentExecutions: aws.Int32(1)})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				o, _ := l.GetFunctionConcurrency(ctx(), &lambda.GetFunctionConcurrencyInput{FunctionName: f})
				return o.ReservedConcurrentExecutions != nil
			}},
		{"DeleteFunctionConcurrency", func(t *testing.T, l *fakes.Lambda) {
			if _, err := l.PutFunctionConcurrency(ctx(), &lambda.PutFunctionConcurrencyInput{FunctionName: f, ReservedConcurrentExecutions: aws.Int32(1)}); err != nil {
				t.Fatal(err)
			}
		},
			func(l *fakes.Lambda) error {
				_, err := l.DeleteFunctionConcurrency(ctx(), &lambda.DeleteFunctionConcurrencyInput{FunctionName: f})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				o, _ := l.GetFunctionConcurrency(ctx(), &lambda.GetFunctionConcurrencyInput{FunctionName: f})
				return o.ReservedConcurrentExecutions == nil
			}},
		{"PutProvisionedConcurrencyConfig", func(t *testing.T, l *fakes.Lambda) { withAlias(t, l) },
			func(l *fakes.Lambda) error {
				_, err := l.PutProvisionedConcurrencyConfig(ctx(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: live, ProvisionedConcurrentExecutions: aws.Int32(1)})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool { return l.ProvisionedConfigCount(fn) == 1 }},
		{"DeleteProvisionedConcurrencyConfig", func(t *testing.T, l *fakes.Lambda) { withAlias(t, l); putProv(t, l, 1) },
			func(l *fakes.Lambda) error {
				_, err := l.DeleteProvisionedConcurrencyConfig(ctx(), &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: live})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool { return l.ProvisionedConfigCount(fn) == 0 }},
		{"PutFunctionEventInvokeConfig", none,
			func(l *fakes.Lambda) error {
				_, err := l.PutFunctionEventInvokeConfig(ctx(), &lambda.PutFunctionEventInvokeConfigInput{FunctionName: f, MaximumRetryAttempts: aws.Int32(0)})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				_, err := l.GetFunctionEventInvokeConfig(ctx(), &lambda.GetFunctionEventInvokeConfigInput{FunctionName: f})
				return err == nil
			}},
		{"DeleteFunctionEventInvokeConfig", func(t *testing.T, l *fakes.Lambda) {
			if _, err := l.PutFunctionEventInvokeConfig(ctx(), &lambda.PutFunctionEventInvokeConfigInput{FunctionName: f, MaximumRetryAttempts: aws.Int32(0)}); err != nil {
				t.Fatal(err)
			}
		},
			func(l *fakes.Lambda) error {
				_, err := l.DeleteFunctionEventInvokeConfig(ctx(), &lambda.DeleteFunctionEventInvokeConfigInput{FunctionName: f})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				_, err := l.GetFunctionEventInvokeConfig(ctx(), &lambda.GetFunctionEventInvokeConfigInput{FunctionName: f})
				return err != nil
			}},
		{"TagResource", none,
			func(l *fakes.Lambda) error {
				_, err := l.TagResource(ctx(), &lambda.TagResourceInput{Resource: arn, Tags: map[string]string{"k": "v"}})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				o, _ := l.ListTags(ctx(), &lambda.ListTagsInput{Resource: arn})
				return o.Tags["k"] == "v"
			}},
		{"UntagResource", none,
			func(l *fakes.Lambda) error {
				_, err := l.UntagResource(ctx(), &lambda.UntagResourceInput{Resource: arn, TagKeys: []string{"service"}})
				return err
			},
			func(t *testing.T, l *fakes.Lambda) bool {
				o, _ := l.ListTags(ctx(), &lambda.ListTagsInput{Resource: arn})
				_, has := o.Tags["service"]
				return !has
			}},
	}
	if len(cases) != 15 {
		t.Fatalf("%d cases, want one per LambdaWriter method (15)", len(cases))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			l := newLambda(t)
			c.setup(t, l)
			l.LoseResponse(c.name, 1)
			if err := c.call(l); !errors.Is(err, fakes.ErrResponseLost) {
				t.Fatalf("err = %v, want ErrResponseLost", err)
			}
			if !c.applied(t, l) {
				t.Fatal("the change was not applied")
			}
		})
	}
}

// T0 run 19bf12f0 (us-east-2): AWS rejected the environment key "A" with a 400
// ValidationException because keys must match [a-zA-Z]([a-zA-Z0-9_])+.
func TestLambdaRejectsInvalidEnvironmentKeys(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	revBefore := aws.ToString(latest(t, l).RevisionId)
	for _, k := range []string{"A", "1AB", "_AB", "A-B", "A B", ""} {
		_, err := l.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{
			FunctionName: aws.String(fn), Environment: &types.Environment{Variables: map[string]string{k: "v"}}})
		if apiCode(err) != "ValidationException" {
			t.Fatalf("UpdateFunctionConfiguration key %q: err = %v", k, err)
		}
		_, err = l.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
			FunctionName: aws.String("other"), Environment: &types.Environment{Variables: map[string]string{k: "v"}}})
		if apiCode(err) != "ValidationException" {
			t.Fatalf("CreateFunction key %q: err = %v", k, err)
		}
	}
	if aws.ToString(latest(t, l).RevisionId) != revBefore {
		t.Fatal("a rejected update moved the RevisionId")
	}
	if _, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String("other")}); err == nil {
		t.Fatal("a rejected CreateFunction created the function")
	}
	for _, k := range []string{"AB", "PARITY_A", "a1", "Key_2"} {
		if _, err := l.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{
			FunctionName: aws.String(fn), Environment: &types.Environment{Variables: map[string]string{k: "v"}}}); err != nil {
			t.Fatalf("valid key %q rejected: %v", k, err)
		}
	}
}

// T0 run 19bf12f0: PutFunctionConcurrency, PutProvisionedConcurrencyConfig,
// TagResource and UntagResource moved the RevisionId of $LATEST on AWS (the
// tags and untag effect was reported by the owner: the log only shows that the
// revision differs after both; DeleteFunctionConcurrency is by symmetry).
func TestLambdaRevisionIdMovesWithConcurrencyAndTags(t *testing.T) {
	t.Parallel()
	f := aws.String(fn)
	arn := aws.String(fakes.FunctionARN(fn))
	cases := []struct {
		name string
		call func(l *fakes.Lambda) error
	}{
		{"PutFunctionConcurrency", func(l *fakes.Lambda) error {
			_, err := l.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: f, ReservedConcurrentExecutions: aws.Int32(1)})
			return err
		}},
		{"DeleteFunctionConcurrency", func(l *fakes.Lambda) error {
			_, err := l.DeleteFunctionConcurrency(t.Context(), &lambda.DeleteFunctionConcurrencyInput{FunctionName: f})
			return err
		}},
		{"PutProvisionedConcurrencyConfig", func(l *fakes.Lambda) error {
			_, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(1)})
			return err
		}},
		{"TagResource", func(l *fakes.Lambda) error {
			_, err := l.TagResource(t.Context(), &lambda.TagResourceInput{Resource: arn, Tags: map[string]string{"a": "b"}})
			return err
		}},
		{"UntagResource", func(l *fakes.Lambda) error {
			_, err := l.UntagResource(t.Context(), &lambda.UntagResourceInput{Resource: arn, TagKeys: []string{"service"}})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newLambda(t)
			withAlias(t, l)
			before := aws.ToString(latest(t, l).RevisionId)
			aliasBefore, _ := l.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: f, Name: aws.String("live")})
			if err := tc.call(l); err != nil {
				t.Fatal(err)
			}
			if after := aws.ToString(latest(t, l).RevisionId); after == before {
				t.Fatalf("%s did not move the RevisionId of $LATEST", tc.name)
			}
			// It is a change of the function resource, not of its code: nothing new to publish.
			if v := publish(t, l); v != "1" {
				t.Fatalf("%s made $LATEST publishable: version %s", tc.name, v)
			}
			aliasAfter, _ := l.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: f, Name: aws.String("live")})
			if aws.ToString(aliasAfter.RevisionId) != aws.ToString(aliasBefore.RevisionId) {
				t.Fatalf("%s moved the alias RevisionId", tc.name)
			}
		})
	}
}

// Not confirmed by the T0 log, so the fake keeps them unchanged: the next owner
// run settles them.
func TestLambdaRevisionIdUnconfirmedOperationsStayUnchanged(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	before := aws.ToString(latest(t, l).RevisionId)
	if _, err := l.PutFunctionEventInvokeConfig(t.Context(), &lambda.PutFunctionEventInvokeConfigInput{FunctionName: aws.String(fn), MaximumRetryAttempts: aws.Int32(0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.DeleteFunctionEventInvokeConfig(t.Context(), &lambda.DeleteFunctionEventInvokeConfigInput{FunctionName: aws.String(fn)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), Description: aws.String("d")}); err != nil {
		t.Fatal(err)
	}
	if after := aws.ToString(latest(t, l).RevisionId); after != before {
		t.Fatalf("RevisionId of $LATEST changed %s -> %s", before, after)
	}
}

// T0 run d15f566a (revision_id_changing_operations): Put and Delete of the
// provisioned concurrency of an ALIAS change the RevisionId of the version the
// alias points to (version, aliasFn), and Delete also the one of $LATEST; the
// alias's own RevisionId stays. On a version qualifier it is unconfirmed and the
// version does not move.
func TestLambdaProvisionedConcurrencyOnAnAliasMovesTheVersionRevision(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	f := aws.String(fn)
	rev := func(q string) string {
		out, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: f, Qualifier: aws.String(q)})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(out.Configuration.RevisionId)
	}
	aliasRev := func() string {
		a, err := l.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: f, Name: aws.String("live")})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(a.RevisionId)
	}
	snap := func() (lat, ver, viaAlias, alias string) {
		return aws.ToString(latest(t, l).RevisionId), rev("1"), rev("live"), aliasRev()
	}
	l0, v0, a0, al0 := snap()
	if v0 != a0 {
		t.Fatalf("GetFunction(alias) %s is not the version's %s", a0, v0)
	}
	if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	l1, v1, a1, al1 := snap()
	if l1 == l0 || v1 == v0 || a1 == a0 || al1 != al0 || v1 != a1 {
		t.Fatalf("Put on the alias: latest %s->%s version %s->%s aliasFn %s->%s alias %s->%s", l0, l1, v0, v1, a0, a1, al0, al1)
	}
	if _, err := l.DeleteProvisionedConcurrencyConfig(t.Context(), &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: aws.String("live")}); err != nil {
		t.Fatal(err)
	}
	l2, v2, a2, al2 := snap()
	if l2 == l1 || v2 == v1 || a2 == a1 || al2 != al1 {
		t.Fatalf("Delete on the alias: latest %s->%s version %s->%s aliasFn %s->%s alias %s->%s", l1, l2, v1, v2, a1, a2, al1, al2)
	}
	// Unconfirmed: a version qualifier does not move the version.
	if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: aws.String("1"), ProvisionedConcurrentExecutions: aws.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	if got := rev("1"); got != v2 {
		t.Fatalf("Put on a version qualifier moved the version RevisionId %s -> %s", v2, got)
	}
}

func listedVersions(t *testing.T, l *fakes.Lambda) []types.FunctionConfiguration {
	t.Helper()
	out, err := l.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn)})
	if err != nil {
		t.Fatal(err)
	}
	return out.Versions
}

func updateStatus(t *testing.T, l *fakes.Lambda) types.LastUpdateStatus {
	t.Helper()
	return latest(t, l).LastUpdateStatus
}

// T0 run 19bf12f0, update_in_progress_409: right after an update the function is
// InProgress and UpdateFunctionConfiguration, PublishVersion and UpdateFunctionCode
// answer 409 ResourceConflictException until it settles.
func TestLambdaUpdateLeavesFunctionInProgressAnd409UntilSettled(t *testing.T) {
	t.Parallel()
	f := aws.String(fn)
	calls := map[string]func(l *fakes.Lambda) error{
		"UpdateFunctionConfiguration": func(l *fakes.Lambda) error {
			_, err := setMemory(t, l, 256, nil)
			return err
		},
		"PublishVersion": func(l *fakes.Lambda) error {
			_, err := l.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: f})
			return err
		},
		"UpdateFunctionCode": func(l *fakes.Lambda) error {
			_, err := l.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: f, ZipFile: []byte("v3")})
			return err
		},
	}
	for first, start := range map[string]func(l *fakes.Lambda) (types.LastUpdateStatus, error){
		"config": func(l *fakes.Lambda) (types.LastUpdateStatus, error) {
			out, err := setMemory(t, l, 192, nil)
			return out.LastUpdateStatus, err
		},
		"code": func(l *fakes.Lambda) (types.LastUpdateStatus, error) {
			out, err := l.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: f, ZipFile: []byte("v2")})
			return out.LastUpdateStatus, err
		},
	} {
		for name, call := range calls {
			t.Run(first+"/"+name, func(t *testing.T) {
				t.Parallel()
				l := newLambdaSettling(t)
				l.SetRevisionMovesOnSettle(false)
				st, err := start(l)
				if err != nil || st != types.LastUpdateStatusInProgress {
					t.Fatalf("update output status = %q, err %v", st, err)
				}
				before := latest(t, l) // this read is the one InProgress read
				if before.LastUpdateStatus != types.LastUpdateStatusInProgress {
					t.Fatalf("first read status = %q", before.LastUpdateStatus)
				}
				// The state is read BEFORE the rejected call (the InProgress read above) and
				// compared AFTER it. The RevisionId move on settle is off for this test: with
				// it on, the revision after the settle would differ from the one before even
				// when the rejected call changed nothing, and a rejected call that bumped the
				// revision could not be told apart.
				versionsBefore := len(listedVersions(t, l))
				err = call(l)
				if !isType[*types.ResourceConflictException](err) {
					t.Fatalf("%s while InProgress: err = %v", name, err)
				}
				after := latest(t, l)
				if after.LastUpdateStatus != types.LastUpdateStatusSuccessful {
					t.Fatalf("status after the pending read = %q", after.LastUpdateStatus)
				}
				if aws.ToString(after.RevisionId) != aws.ToString(before.RevisionId) ||
					aws.ToString(after.CodeSha256) != aws.ToString(before.CodeSha256) ||
					aws.ToInt32(after.MemorySize) != aws.ToInt32(before.MemorySize) ||
					aws.ToInt32(after.Timeout) != aws.ToInt32(before.Timeout) ||
					aws.ToString(after.Description) != aws.ToString(before.Description) {
					t.Fatalf("the rejected %s changed the function: revision %s -> %s, code %s -> %s", name, aws.ToString(before.RevisionId), aws.ToString(after.RevisionId), aws.ToString(before.CodeSha256), aws.ToString(after.CodeSha256))
				}
				if got := len(listedVersions(t, l)); got != versionsBefore {
					t.Fatalf("the rejected %s changed the versions: %d -> %d", name, versionsBefore, got)
				}
				if err := call(l); err != nil {
					t.Fatalf("%s once settled: %v", name, err)
				}
			})
		}
	}
}

func TestLambdaSettleReadsAreConfigurable(t *testing.T) {
	t.Parallel()
	l := newLambdaSettling(t)
	l.SetUpdateSettleReads(3)
	if _, err := setMemory(t, l, 192, nil); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if st := updateStatus(t, l); st != types.LastUpdateStatusInProgress {
			t.Fatalf("read %d: status %q, want InProgress", i, st)
		}
	}
	if st := updateStatus(t, l); st != types.LastUpdateStatusSuccessful {
		t.Fatalf("read 4: status %q, want Successful", st)
	}
	// 0 settles at once; SettleUpdate settles an update in progress.
	l.SetUpdateSettleReads(0)
	out, err := setMemory(t, l, 256, nil)
	if err != nil || out.LastUpdateStatus != types.LastUpdateStatusSuccessful {
		t.Fatalf("instant update: %q, %v", out.LastUpdateStatus, err)
	}
	l.SetUpdateSettleReads(5)
	if _, err := setMemory(t, l, 512, nil); err != nil {
		t.Fatal(err)
	}
	if err := l.SettleUpdate(fn); err != nil {
		t.Fatal(err)
	}
	if _, err := setMemory(t, l, 1024, nil); err != nil {
		t.Fatalf("update after SettleUpdate: %v", err)
	}
}

func TestLambdaOnlyLatestReadsAdvanceTheUpdate(t *testing.T) {
	t.Parallel()
	l := newLambdaSettling(t)
	withAlias(t, l) // publishes before any update: settled
	if _, err := setMemory(t, l, 192, nil); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"1", "live"} {
		out, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fn), Qualifier: aws.String(q)})
		if err != nil || out.Configuration.LastUpdateStatus == types.LastUpdateStatusInProgress {
			t.Fatalf("qualifier %s: %v status %q (a published version is a settled snapshot)", q, err, out.Configuration.LastUpdateStatus)
		}
	}
	if _, err := l.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn)}); err != nil {
		t.Fatal(err)
	}
	if st := updateStatus(t, l); st != types.LastUpdateStatusInProgress {
		t.Fatalf("reads of a version or a list advanced the update: %q", st)
	}
}

func TestLambdaUpdateCodeWithPublishYieldsASettledVersion(t *testing.T) {
	t.Parallel()
	l := newLambdaSettling(t)
	out, err := l.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(fn), ZipFile: []byte("v2"), Publish: true})
	if err != nil || aws.ToString(out.Version) != "1" || out.LastUpdateStatus != types.LastUpdateStatusSuccessful {
		t.Fatalf("publish in the update call: %+v, %v", out, err)
	}
	if st := updateStatus(t, l); st != types.LastUpdateStatusInProgress {
		t.Fatalf("$LATEST status = %q, want InProgress", st)
	}
}

func addPerm(l *fakes.Lambda, sid string, rev, qualifier *string) error {
	_, err := l.AddPermission(context.Background(), &lambda.AddPermissionInput{
		FunctionName: aws.String(fn), StatementId: aws.String(sid), Action: aws.String("lambda:InvokeFunction"),
		Principal: aws.String("events.amazonaws.com"), RevisionId: rev, Qualifier: qualifier,
	})
	return err
}

func getPolicy(t *testing.T, l *fakes.Lambda, qualifier *string) *lambda.GetPolicyOutput {
	t.Helper()
	out, err := l.GetPolicy(t.Context(), &lambda.GetPolicyInput{FunctionName: aws.String(fn), Qualifier: qualifier})
	if err != nil {
		t.Fatalf("GetPolicy: %v", err)
	}
	return out
}

// T0 run 19bf12f0 (permissions_duplicate_vs_stale): the first AddPermission, on
// a function with no policy, carried the function's RevisionId and AWS answered
// 412 "Call the GetPolicy API to retrieve the latest Revision Id". AddPermission
// is guarded by the revision of the policy.
func TestLambdaAddPermissionIsGuardedByThePolicyRevision(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	r0 := latest(t, l).RevisionId
	if err := addPerm(l, "s1", r0, nil); !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("first AddPermission with the function RevisionId: %v", err)
	}
	if _, err := l.GetPolicy(t.Context(), &lambda.GetPolicyInput{FunctionName: aws.String(fn)}); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("a rejected AddPermission created a policy: %v", err)
	}
	if err := addPerm(l, "s1", nil, nil); err != nil {
		t.Fatal(err)
	}
	p1 := getPolicy(t, l, nil)
	if aws.ToString(p1.RevisionId) == "" || aws.ToString(p1.RevisionId) == aws.ToString(r0) {
		t.Fatalf("policy RevisionId %q must exist and differ from the function's %q", aws.ToString(p1.RevisionId), aws.ToString(r0))
	}
	if !strings.Contains(aws.ToString(p1.Policy), `"Sid":"s1"`) {
		t.Fatalf("policy %s lacks the statement", aws.ToString(p1.Policy))
	}
	// A permission does not move the function's RevisionId (T0 run: an update with
	// the RevisionId read before the permission was accepted).
	if got := aws.ToString(latest(t, l).RevisionId); got != aws.ToString(r0) {
		t.Fatalf("AddPermission moved the function RevisionId %s -> %s", aws.ToString(r0), got)
	}
	if _, err := setMemory(t, l, 256, r0); err != nil {
		t.Fatalf("update with the pre-permission RevisionId: %v", err)
	}
	// The function's current RevisionId is not the policy's.
	if err := addPerm(l, "s2", latest(t, l).RevisionId, nil); !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("AddPermission with the function RevisionId: %v", err)
	}
	if err := addPerm(l, "s2", p1.RevisionId, nil); err != nil {
		t.Fatalf("AddPermission with the policy RevisionId: %v", err)
	}
	p2 := getPolicy(t, l, nil)
	if aws.ToString(p2.RevisionId) == aws.ToString(p1.RevisionId) {
		t.Fatal("AddPermission did not move the policy RevisionId")
	}
	// The retry of the call that already succeeded, with its old revision: the
	// duplicate statement id is evaluated before the revision (T0 run d15f566a,
	// dup_stale_revision and retry_same_call: 409, not 412).
	if err := addPerm(l, "s2", p1.RevisionId, nil); !isType[*types.ResourceConflictException](err) {
		t.Fatalf("retry with the old policy revision: %v", err)
	}
	// A new statement id with the old revision is still stale.
	if err := addPerm(l, "s3", p1.RevisionId, nil); !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("new statement id with the old policy revision: %v", err)
	}
	// Duplicate statement id with the current revision, and without any.
	for _, rev := range []*string{p2.RevisionId, nil} {
		if err := addPerm(l, "s2", rev, nil); !isType[*types.ResourceConflictException](err) {
			t.Fatalf("duplicate statement id: %v", err)
		}
	}
	if got := aws.ToString(getPolicy(t, l, nil).RevisionId); got != aws.ToString(p2.RevisionId) {
		t.Fatal("a rejected AddPermission moved the policy RevisionId")
	}
}

func TestLambdaRemovePermissionAndPolicyLifecycle(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	remove := func(sid string, rev *string) error {
		_, err := l.RemovePermission(ctx, &lambda.RemovePermissionInput{FunctionName: aws.String(fn), StatementId: aws.String(sid), RevisionId: rev})
		return err
	}
	if err := remove("s1", nil); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("RemovePermission with no policy: %v", err)
	}
	if err := addPerm(l, "s1", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := addPerm(l, "s2", getPolicy(t, l, nil).RevisionId, nil); err != nil {
		t.Fatal(err)
	}
	cur := getPolicy(t, l, nil).RevisionId
	if err := remove("s2", aws.String("stale")); !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("stale revision: %v", err)
	}
	if err := remove("nope", cur); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("missing statement: %v", err)
	}
	if err := remove("s2", latest(t, l).RevisionId); !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("the function RevisionId is not accepted: %v", err)
	}
	// A statement that does not exist is a 404 even with a stale RevisionId (T0 run d15f566a).
	if err := remove("nope", aws.String("stale")); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("missing statement with a stale revision: %v", err)
	}
	if err := remove("s2", cur); err != nil {
		t.Fatal(err)
	}
	after := getPolicy(t, l, nil)
	if aws.ToString(after.RevisionId) == aws.ToString(cur) || strings.Contains(aws.ToString(after.Policy), "s2") {
		t.Fatalf("RemovePermission did not change the policy: %+v", after)
	}
	if err := remove("s2", nil); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("removing again: %v", err)
	}
	if err := remove("s1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.GetPolicy(ctx, &lambda.GetPolicyInput{FunctionName: aws.String(fn)}); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("GetPolicy after removing the last statement: %v", err)
	}
}

func TestLambdaPoliciesArePerQualifier(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	live := aws.String("live")
	if err := addPerm(l, "q", nil, live); err != nil {
		t.Fatal(err)
	}
	if _, err := l.GetPolicy(t.Context(), &lambda.GetPolicyInput{FunctionName: aws.String(fn)}); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("the alias statement leaked into the $LATEST policy: %v", err)
	}
	pq := getPolicy(t, l, live)
	if !strings.Contains(aws.ToString(pq.Policy), fakes.FunctionARN(fn)+":live") {
		t.Fatalf("policy of the alias: %s", aws.ToString(pq.Policy))
	}
	if err := addPerm(l, "q2", latest(t, l).RevisionId, live); !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("the function RevisionId on a qualified policy: %v", err)
	}
	if err := addPerm(l, "q2", aws.String(aws.ToString(latest(t, l).RevisionId)), nil); !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("a revision on a function with no $LATEST policy: %v", err)
	}
	if err := addPerm(l, "q2", pq.RevisionId, live); err != nil {
		t.Fatal(err)
	}
	if err := addPerm(l, "x", nil, aws.String("nope")); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("missing qualifier: %v", err)
	}
	// $LATEST and no qualifier are the same policy.
	if err := addPerm(l, "l1", nil, aws.String("$LATEST")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(aws.ToString(getPolicy(t, l, nil).Policy), `"l1"`) {
		t.Fatal("$LATEST qualifier and no qualifier are different policies")
	}
}

// T0 run d15f566a (permissions_qualifier_revision, revision_id_changing_operations):
// for a qualifier that is an alias the RevisionId of the policy IS the alias
// RevisionId; AddPermission and RemovePermission with Qualifier=alias change it
// and leave $LATEST and the version alone.
func TestLambdaAliasPolicyRevisionIsTheAliasRevision(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	f := aws.String(fn)
	live := aws.String("live")
	aliasRev := func() string {
		a, err := l.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: f, Name: live})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(a.RevisionId)
	}
	versionRev := func() string {
		out, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: f, Qualifier: live})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(out.Configuration.RevisionId)
	}
	l0, v0, a0 := aws.ToString(latest(t, l).RevisionId), versionRev(), aliasRev()
	if err := addPerm(l, "q0", nil, live); err != nil {
		t.Fatal(err)
	}
	a1 := aliasRev()
	if a1 == a0 {
		t.Fatal("AddPermission with Qualifier=alias did not change the alias RevisionId")
	}
	if got := aws.ToString(getPolicy(t, l, live).RevisionId); got != a1 {
		t.Fatalf("GetPolicy(alias).RevisionId %s is not the alias RevisionId %s", got, a1)
	}
	if aws.ToString(latest(t, l).RevisionId) != l0 || versionRev() != v0 {
		t.Fatal("a qualified permission moved $LATEST or the version RevisionId")
	}
	// Accepted: the alias RevisionId. Not accepted: $LATEST's, GetFunction(qualifier)'s, a stale one.
	for name, rev := range map[string]string{"latest": l0, "getFunctionQualifier": v0, "stale": a0} {
		if err := addPerm(l, "x-"+name, aws.String(rev), live); !isType[*types.PreconditionFailedException](err) {
			t.Fatalf("AddPermission with the %s RevisionId: %v", name, err)
		}
	}
	if err := addPerm(l, "q1", aws.String(a1), live); err != nil {
		t.Fatal(err)
	}
	a2 := aliasRev()
	if a2 == a1 || aws.ToString(getPolicy(t, l, live).RevisionId) != a2 {
		t.Fatalf("second AddPermission: alias %s -> %s, policy %s", a1, a2, aws.ToString(getPolicy(t, l, live).RevisionId))
	}
	// RemovePermission: the version's RevisionId (GetFunction(qualifier)) is a 412
	// for a statement that exists, a 404 for one that does not.
	rm := func(sid string, rev string) error {
		_, err := l.RemovePermission(t.Context(), &lambda.RemovePermissionInput{FunctionName: f, StatementId: aws.String(sid), Qualifier: live, RevisionId: aws.String(rev)})
		return err
	}
	if err := rm("q1", v0); !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("remove existing statement with the version RevisionId: %v", err)
	}
	if err := rm("never-added", v0); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("remove missing statement with the version RevisionId: %v", err)
	}
	if err := rm("q1", a2); err != nil {
		t.Fatal(err)
	}
	a3 := aliasRev()
	if a3 == a2 {
		t.Fatal("RemovePermission with Qualifier=alias did not change the alias RevisionId")
	}
	// Removing the last statement also moves the alias RevisionId (T0 run: remove_permission_qualified_alias.alias changed).
	if err := rm("q0", a3); err != nil {
		t.Fatal(err)
	}
	if aliasRev() == a3 {
		t.Fatal("removing the last statement did not change the alias RevisionId")
	}
	if aws.ToString(latest(t, l).RevisionId) != l0 || versionRev() != v0 {
		t.Fatal("a qualified permission moved $LATEST or the version RevisionId")
	}
	// Moving the alias changes the RevisionId the policy is guarded by (single source of truth).
	if err := addPerm(l, "r0", nil, live); err != nil {
		t.Fatal(err)
	}
	pol := aws.ToString(getPolicy(t, l, live).RevisionId)
	if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: f, Name: live, Description: aws.String("d")}); err != nil {
		t.Fatal(err)
	}
	if err := addPerm(l, "r1", aws.String(pol), live); !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("policy revision read before UpdateAlias: %v", err)
	}
}

func publishMany(t *testing.T, l *fakes.Lambda, n int) {
	t.Helper()
	for i := range n {
		if _, err := setMemory(t, l, int32(128+i), nil); err != nil {
			t.Fatal(err)
		}
		publish(t, l)
	}
}

func listPage(t *testing.T, l *fakes.Lambda, maxItems *int32, marker *string) *lambda.ListVersionsByFunctionOutput {
	t.Helper()
	out, err := l.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn), MaxItems: maxItems, Marker: marker})
	if err != nil {
		t.Fatalf("ListVersionsByFunction: %v", err)
	}
	return out
}

// T0 run 19bf12f0 (list_versions_paging): AWS pages ListVersionsByFunction with
// MaxItems and Marker/NextMarker; the fake returned everything at once.
func TestLambdaListVersionsPagesLike50ByDefault(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	publishMany(t, l, 120)
	var got []string
	var marker *string
	pages := 0
	for {
		out := listPage(t, l, nil, marker)
		pages++
		if len(out.Versions) > 50 {
			t.Fatalf("page %d has %d versions, the default page is 50", pages, len(out.Versions))
		}
		for _, v := range out.Versions {
			got = append(got, aws.ToString(v.Version))
		}
		if out.NextMarker == nil {
			break
		}
		if len(out.Versions) != 50 {
			t.Fatalf("page %d is short (%d) but has a NextMarker", pages, len(out.Versions))
		}
		marker = out.NextMarker
	}
	if pages != 3 || len(got) != 121 || got[0] != "$LATEST" || got[1] != "1" || got[120] != "120" {
		t.Fatalf("pages %d, %d versions, first %v last %s", pages, len(got), got[:2], got[len(got)-1])
	}
	for i := 1; i < len(got); i++ {
		if got[i] != strconv.Itoa(i) {
			t.Fatalf("version %d is %q: not contiguous and ordered", i, got[i])
		}
	}
}

func TestLambdaListVersionsRespectsMaxItemsAndMarker(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	publishMany(t, l, 3)
	p1 := listPage(t, l, aws.Int32(2), nil)
	if len(p1.Versions) != 2 || p1.NextMarker == nil || aws.ToString(p1.Versions[0].Version) != "$LATEST" || aws.ToString(p1.Versions[1].Version) != "1" {
		t.Fatalf("page 1: %+v", p1)
	}
	p2 := listPage(t, l, aws.Int32(2), p1.NextMarker)
	if len(p2.Versions) != 2 || p2.NextMarker != nil || aws.ToString(p2.Versions[0].Version) != "2" || aws.ToString(p2.Versions[1].Version) != "3" {
		t.Fatalf("page 2: %+v", p2)
	}
	// Exactly MaxItems left: no NextMarker.
	if p := listPage(t, l, aws.Int32(4), nil); len(p.Versions) != 4 || p.NextMarker != nil {
		t.Fatalf("exact page: %d versions, marker %v", len(p.Versions), p.NextMarker)
	}
	// A version deleted between two pages does not break the marker.
	p1 = listPage(t, l, aws.Int32(2), nil)
	if _, err := l.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(fn), Qualifier: aws.String("2")}); err != nil {
		t.Fatal(err)
	}
	if p := listPage(t, l, aws.Int32(2), p1.NextMarker); len(p.Versions) != 1 || aws.ToString(p.Versions[0].Version) != "3" {
		t.Fatalf("page after a deletion: %+v", p.Versions)
	}
	// Documented validation (unconfirmed by the T0 log).
	for _, bad := range []int32{0, -1, 10001} {
		if _, err := l.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn), MaxItems: aws.Int32(bad)}); apiCode(err) != "ValidationException" {
			t.Fatalf("MaxItems %d: %v", bad, err)
		}
	}
	if _, err := l.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn), Marker: aws.String("garbage")}); !isType[*types.InvalidParameterValueException](err) {
		t.Fatalf("bad marker: %v", err)
	}
}

// T0 run 19bf12f0 (validation_errors, alias_routing): AWS answered HTTP 400 to
// all of these. The error code is ValidationException from the API
// documentation (unconfirmed by the log, except for the environment keys and
// the function name pattern).
func TestLambdaValidatesInputs(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	f := aws.String(fn)
	role := aws.String("arn:aws:iam::123456789012:role/r")
	upd := func(in lambda.UpdateFunctionConfigurationInput) error {
		in.FunctionName = f
		_, err := l.UpdateFunctionConfiguration(t.Context(), &in)
		return err
	}
	create := func(name string, mut func(*lambda.CreateFunctionInput)) error {
		in := &lambda.CreateFunctionInput{FunctionName: aws.String(name), Role: role, Runtime: types.RuntimeProvidedal2023}
		mut(in)
		_, err := l.CreateFunction(t.Context(), in)
		return err
	}
	none := func(*lambda.CreateFunctionInput) {}
	weight := func(w float64) *types.AliasRoutingConfiguration {
		return &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"1": w}}
	}
	cases := map[string]error{
		"memory 1":       upd(lambda.UpdateFunctionConfigurationInput{MemorySize: aws.Int32(1)}),
		"memory 127":     upd(lambda.UpdateFunctionConfigurationInput{MemorySize: aws.Int32(127)}),
		"memory 10241":   upd(lambda.UpdateFunctionConfigurationInput{MemorySize: aws.Int32(10241)}),
		"timeout 0":      upd(lambda.UpdateFunctionConfigurationInput{Timeout: aws.Int32(0)}),
		"timeout 901":    upd(lambda.UpdateFunctionConfigurationInput{Timeout: aws.Int32(901)}),
		"runtime":        upd(lambda.UpdateFunctionConfigurationInput{Runtime: types.Runtime("pythonx.y")}),
		"role":           upd(lambda.UpdateFunctionConfigurationInput{Role: aws.String("not-an-arn")}),
		"create name":    create("bad name!", none),
		"create memory":  create("n1", func(in *lambda.CreateFunctionInput) { in.MemorySize = aws.Int32(64) }),
		"create timeout": create("n2", func(in *lambda.CreateFunctionInput) { in.Timeout = aws.Int32(1000) }),
		"create runtime": create("n3", func(in *lambda.CreateFunctionInput) { in.Runtime = "nope" }),
		"create role":    create("n4", func(in *lambda.CreateFunctionInput) { in.Role = aws.String("not-an-arn") }),
		"lookup name": func() error {
			_, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String("x y!")})
			return err
		}(),
		"reserved negative": func() error {
			_, err := l.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: f, ReservedConcurrentExecutions: aws.Int32(-1)})
			return err
		}(),
		"provisioned zero": func() error {
			_, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(0)})
			return err
		}(),
		"weight over 1": func() error {
			_, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: f, Name: aws.String("live"), RoutingConfig: weight(1.5)})
			return err
		}(),
		"weight negative": func() error {
			_, err := l.CreateAlias(t.Context(), &lambda.CreateAliasInput{FunctionName: f, Name: aws.String("w"), FunctionVersion: aws.String("1"), RoutingConfig: weight(-0.1)})
			return err
		}(),
	}
	for name, err := range cases {
		if apiCode(err) != "ValidationException" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if m := aws.ToInt32(latest(t, l).MemorySize); m != 128 {
		t.Fatalf("a rejected update changed the memory to %d", m)
	}
	// Valid edges and a name with a dot or an ARN are accepted.
	for _, in := range []lambda.UpdateFunctionConfigurationInput{{MemorySize: aws.Int32(128)}, {MemorySize: aws.Int32(10240)}, {Timeout: aws.Int32(900)}, {Timeout: aws.Int32(1)}, {Role: role}} {
		if err := upd(in); err != nil {
			t.Fatalf("valid input rejected: %v", err)
		}
	}
	if _, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fakes.FunctionARN(fn))}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String("no.such")}); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("a valid but unknown name: %v", err)
	}
	if _, err := l.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: f, ReservedConcurrentExecutions: aws.Int32(0)}); err != nil {
		t.Fatalf("reserved concurrency 0 (throttle everything) is valid: %v", err)
	}
}

// T0 run 19bf12f0: delete_function delete_missing_version (fake=404 aws=ok) and
// provisioned_concurrency delete_again (fake=404 aws=ok).
func TestLambdaDeletesOfMissingThingsAreOK(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	f := aws.String(fn)
	if _, err := l.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: f, Qualifier: aws.String("99")}); err != nil {
		t.Fatalf("delete a version that does not exist: %v", err)
	}
	if _, err := l.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String("ghost"), Qualifier: aws.String("99")}); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("delete a version of a function that does not exist: %v", err)
	}
	putProv(t, l, 1)
	for i := range 2 {
		if _, err := l.DeleteProvisionedConcurrencyConfig(t.Context(), &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: aws.String("live")}); err != nil {
			t.Fatalf("delete provisioned concurrency, attempt %d: %v", i+1, err)
		}
	}
	if _, err := l.GetProvisionedConcurrencyConfig(t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: aws.String("live")}); !isType[*types.ProvisionedConcurrencyConfigNotFoundException](err) {
		t.Fatalf("get after delete is still a 404: %v", err)
	}
	if _, err := l.DeleteProvisionedConcurrencyConfig(t.Context(), &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: f, Qualifier: aws.String("$LATEST")}); !isType[*types.InvalidParameterValueException](err) {
		t.Fatalf("$LATEST is still not a valid target: %v", err)
	}
}

// The RevisionId of the response of an update is not the one of the settled
// function: it moves on settle by default, as AWS does (T0: settled.revisionEqualsResponse
// = no), also when the update settles at once (settle reads 0: the move happens
// between the response and the first later read). SetRevisionMovesOnSettle(false)
// is the old behavior.
func TestLambdaRevisionMovesOnSettleByDefault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reads int
		off   bool
	}{{"polling", 1, false}, {"instant", 0, false}, {"polling off", 1, true}, {"instant off", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newLambdaSettling(t)
			l.SetUpdateSettleReads(tc.reads)
			if tc.off {
				l.SetRevisionMovesOnSettle(false)
			}
			out, err := setMemory(t, l, 192, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.reads > 0 {
				latest(t, l) // the InProgress read
			}
			settled := latest(t, l)
			if settled.LastUpdateStatus != types.LastUpdateStatusSuccessful {
				t.Fatalf("not settled: %q", settled.LastUpdateStatus)
			}
			same := aws.ToString(settled.RevisionId) == aws.ToString(out.RevisionId)
			if same != tc.off {
				t.Fatalf("response revision equals the settled one = %v, want %v", same, tc.off)
			}
			if again := latest(t, l); aws.ToString(again.RevisionId) != aws.ToString(settled.RevisionId) {
				t.Fatal("the revision kept moving after the update settled")
			}
			// The response revision is stale exactly when the move is on.
			_, err = setMemory(t, l, 256, out.RevisionId)
			if tc.off == isType[*types.PreconditionFailedException](err) {
				t.Fatalf("update with the response revision: %v", err)
			}
		})
	}
}

// The role check only rejects what the T0 log confirmed ("not-an-arn" is a 400):
// a short account id is accepted, as the fixtures of the other tests use one.
func TestLambdaRoleValidationIsAsStrictAsTheLogConfirms(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	for role, ok := range map[string]bool{
		"arn:aws:iam::123:role/r": true, "arn:aws:iam::123456789012:role/svc/r": true,
		"not-an-arn": false, "arn:aws:s3:::bucket": false, "arn:aws:iam::123456789012:user/u": false,
	} {
		_, err := l.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fn), Role: aws.String(role)})
		if (err == nil) != ok {
			t.Errorf("role %q: err = %v, want ok=%v", role, err, ok)
		}
	}
}

// T0 run 272be83e (provisioned_concurrency_alias_move): moving an alias that has
// provisioned concurrency re-provisions it. Right after the call the status is
// IN_PROGRESS and the RevisionId of the new version moved; when it turns READY
// the RevisionIds of the alias, the old version and the new version move.
func TestLambdaMovingAnAliasWithProvisionedConcurrencyReprovisions(t *testing.T) {
	t.Parallel()
	for _, ready := range []int{0, 2} { // 0: the default, the first read after the move is IN_PROGRESS
		l := newLambda(t)
		withAlias(t, l)
		f := aws.String(fn)
		publishMany(t, l, 1) // version 2
		l.SetProvisionedReadyAfter(ready)
		putProv(t, l, 3)
		waitProvReady(t, l)
		rev := func(q string) string {
			out, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: f, Qualifier: aws.String(q)})
			if err != nil {
				t.Fatal(err)
			}
			return aws.ToString(out.Configuration.RevisionId)
		}
		aliasRev := func() string {
			a, err := l.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: f, Name: aws.String("live")})
			if err != nil {
				t.Fatal(err)
			}
			return aws.ToString(a.RevisionId)
		}
		move := func(to string) {
			if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: f, Name: aws.String("live"), FunctionVersion: aws.String(to)}); err != nil {
				t.Fatal(err)
			}
		}
		for _, leg := range []struct{ from, to string }{{"1", "2"}, {"2", "1"}} { // the move and the rollback
			lat0, from0, to0, al0 := aws.ToString(latest(t, l).RevisionId), rev(leg.from), rev(leg.to), aliasRev()
			move(leg.to)
			if got := rev(leg.to); got == to0 {
				t.Fatalf("ready=%d %s->%s: the new version RevisionId did not move right after the call", ready, leg.from, leg.to)
			}
			if aliasRev() == al0 {
				t.Fatalf("ready=%d %s->%s: the alias RevisionId did not move on UpdateAlias", ready, leg.from, leg.to)
			}
			if rev(leg.from) != from0 || aws.ToString(latest(t, l).RevisionId) != lat0 {
				t.Fatalf("ready=%d %s->%s: the old version or $LATEST moved right after the call", ready, leg.from, leg.to)
			}
			immediate := struct{ from, to, alias string }{rev(leg.from), rev(leg.to), aliasRev()}
			for i := range max(ready, 1) {
				g := provStatus(t, l, "live")
				if g.Status != types.ProvisionedConcurrencyStatusEnumInProgress || aws.ToInt32(g.AllocatedProvisionedConcurrentExecutions) != 0 || aws.ToInt32(g.RequestedProvisionedConcurrentExecutions) != 3 {
					t.Fatalf("ready=%d %s->%s read %d = %+v", ready, leg.from, leg.to, i, g)
				}
				if rev(leg.from) != immediate.from || rev(leg.to) != immediate.to || aliasRev() != immediate.alias {
					t.Fatalf("ready=%d %s->%s: a RevisionId moved while IN_PROGRESS", ready, leg.from, leg.to)
				}
			}
			if g := provStatus(t, l, "live"); g.Status != types.ProvisionedConcurrencyStatusEnumReady || aws.ToInt32(g.AllocatedProvisionedConcurrentExecutions) != 3 {
				t.Fatalf("ready=%d %s->%s READY read = %+v", ready, leg.from, leg.to, g)
			}
			if rev(leg.from) == immediate.from || rev(leg.to) == immediate.to || aliasRev() == immediate.alias {
				t.Fatalf("ready=%d %s->%s: at READY the RevisionIds of both versions and the alias must move", ready, leg.from, leg.to)
			}
			if aws.ToString(latest(t, l).RevisionId) != lat0 {
				t.Fatalf("ready=%d %s->%s: $LATEST moved", ready, leg.from, leg.to)
			}
			settled := struct{ from, to, alias string }{rev(leg.from), rev(leg.to), aliasRev()}
			provStatus(t, l, "live")
			if rev(leg.from) != settled.from || rev(leg.to) != settled.to || aliasRev() != settled.alias {
				t.Fatalf("ready=%d %s->%s: a RevisionId moved after READY", ready, leg.from, leg.to)
			}
		}
	}
}

// Moving an alias that has no provisioned concurrency, or changing only its
// description, moves nothing new: no provisioned config appears and the versions
// keep their RevisionId.
func TestLambdaMovingAnAliasWithoutProvisionedConcurrencyChangesNothingElse(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	withAlias(t, l)
	publishMany(t, l, 1)
	f := aws.String(fn)
	rev := func(q string) string {
		out, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: f, Qualifier: aws.String(q)})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(out.Configuration.RevisionId)
	}
	v1, v2 := rev("1"), rev("2")
	if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: f, Name: aws.String("live"), FunctionVersion: aws.String("2")}); err != nil {
		t.Fatal(err)
	}
	if rev("1") != v1 || rev("2") != v2 || l.ProvisionedConfigCount(fn) != 0 {
		t.Fatal("a move of an alias without provisioned concurrency changed a version or created a config")
	}
	// A description-only update with provisioned concurrency does not re-provision.
	putProv(t, l, 1)
	v2 = rev("2")
	if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: f, Name: aws.String("live"), Description: aws.String("d")}); err != nil {
		t.Fatal(err)
	}
	if g := provStatus(t, l, "live"); g.Status != types.ProvisionedConcurrencyStatusEnumReady || rev("2") != v2 {
		t.Fatalf("a description-only update re-provisioned: %+v", g)
	}
}

// A Put during IN_PROGRESS is REJECTED by default (measured on AWS, T0 parity run
// of provisioned_concurrency_put_during_in_progress): HTTP 400
// InvalidParameterValueException, with a changed and with the same value, and the
// config does not change. The switch SetRejectPutDuringProvisioning selects another
// error, or "" (SetAcceptPutDuringProvisioning) to accept it again.
func TestLambdaPutProvisionedConcurrencyDuringInProgressIsRejectedByDefault(t *testing.T) {
	t.Parallel()
	setup := func(code string, override bool) (*fakes.Lambda, *lambda.PutProvisionedConcurrencyConfigInput) {
		l := newLambda(t)
		withAlias(t, l)
		publishMany(t, l, 1) // version 2
		l.SetProvisionedReadyAfter(3)
		putProv(t, l, 1)
		waitProvReady(t, l)
		if override {
			l.SetRejectPutDuringProvisioning(code)
		}
		if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("2")}); err != nil {
			t.Fatal(err)
		}
		return l, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(2)}
	}
	t.Run("default rejects changed and same value", func(t *testing.T) {
		l, in := setup("", false)
		for _, v := range []int32{2, 1} {
			in.ProvisionedConcurrentExecutions = aws.Int32(v)
			_, err := l.PutProvisionedConcurrencyConfig(t.Context(), in)
			if !isType[*types.InvalidParameterValueException](err) {
				t.Fatalf("default Put(%d) during IN_PROGRESS err = %v, want InvalidParameterValueException", v, err)
			}
		}
		g := provStatus(t, l, "live")
		if got := aws.ToInt32(g.RequestedProvisionedConcurrentExecutions); got != 1 || g.Status != types.ProvisionedConcurrencyStatusEnumInProgress || aws.ToInt32(g.AllocatedProvisionedConcurrentExecutions) != 0 {
			t.Fatalf("a rejected Put changed the config: %+v", g)
		}
	})
	t.Run("revisions while the Puts are rejected: only the alias moves", func(t *testing.T) {
		l, in := setup("", false)
		f := aws.String(fn)
		rev := func(q string) string {
			out, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: f, Qualifier: aws.String(q)})
			if err != nil {
				t.Fatal(err)
			}
			return aws.ToString(out.Configuration.RevisionId)
		}
		aliasRev := func() string {
			a, err := l.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: f, Name: aws.String("live")})
			if err != nil {
				t.Fatal(err)
			}
			return aws.ToString(a.RevisionId)
		}
		v1, v2, latest0, al := rev("1"), rev("2"), rev("$LATEST"), aliasRev()
		if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), in); err == nil {
			t.Fatal("not rejected")
		}
		if rev("1") != v1 || rev("2") != v2 || rev("$LATEST") != latest0 {
			t.Fatal("a rejected Put moved a version or $LATEST")
		}
		if aliasRev() == al {
			t.Fatal("a rejected Put did not move the alias RevisionId")
		}
	})
	t.Run("the accept switch restores the old behavior", func(t *testing.T) {
		l, in := setup("", false)
		l.SetAcceptPutDuringProvisioning()
		if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), in); err != nil {
			t.Fatalf("Put with the rejection off: %v", err)
		}
		if got := aws.ToInt32(provStatus(t, l, "live").RequestedProvisionedConcurrentExecutions); got != 2 {
			t.Fatalf("requested = %d, want 2", got)
		}
	})
	t.Run("a Delete during IN_PROGRESS is accepted (unmeasured, the model is unchanged)", func(t *testing.T) {
		l, _ := setup("", false)
		if _, err := l.DeleteProvisionedConcurrencyConfig(t.Context(), &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("live")}); err != nil {
			t.Fatalf("Delete during IN_PROGRESS: %v", err)
		}
	})
	for code, is := range map[string]func(error) bool{
		"ResourceConflictException":      isType[*types.ResourceConflictException],
		"InvalidParameterValueException": isType[*types.InvalidParameterValueException],
	} {
		t.Run("rejects "+code, func(t *testing.T) {
			l, in := setup(code, true)
			_, err := l.PutProvisionedConcurrencyConfig(t.Context(), in)
			if err == nil || !is(err) {
				t.Fatalf("Put during IN_PROGRESS err = %v, want %s", err, code)
			}
			if got := aws.ToInt32(provStatus(t, l, "live").RequestedProvisionedConcurrentExecutions); got != 1 {
				t.Fatalf("a rejected Put changed the config: requested = %d", got)
			}
			waitProvReady(t, l)
			if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), in); err != nil {
				t.Fatalf("Put once READY: %v", err)
			}
			l.SetRejectPutDuringProvisioning("")
		})
	}
	t.Run("unsupported code panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("no panic")
			}
		}()
		newLambda(t).SetRejectPutDuringProvisioning("Nope")
	})
}

// waitProvReady reads the provisioned concurrency of the live alias until it is READY: every read
// moves the fake's countdown (SetProvisionedReadyAfter).
func waitProvReady(t *testing.T, l *fakes.Lambda) {
	t.Helper()
	for {
		if provStatus(t, l, "live").Status == types.ProvisionedConcurrencyStatusEnumReady {
			return
		}
	}
}
