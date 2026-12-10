package fakes_test

import (
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

var (
	_ awsapi.Lambda            = (*fakes.Lambda)(nil)
	_ awsapi.LambdaReader      = (*fakes.Lambda)(nil)
	_ awsapi.LambdaWriter      = (*fakes.Lambda)(nil)
	_ awsapi.LambdaInvoker     = (*fakes.Lambda)(nil)
	_ awsapi.LambdaPermissions = (*fakes.Lambda)(nil)
	_ awsapi.S3                = (*fakes.S3)(nil)
	_ awsapi.GitHub            = (*fakes.GitHub)(nil)
	_ awsapi.CloudFormation    = (*fakes.CloudFormation)(nil)
)

const fn = "tracehttp-dev-handler"

// newLambda returns a fake whose updates settle at once, so the tests of every
// other behavior can chain updates and publications. The InProgress window has its
// own tests (newLambdaSettling).
func newLambda(t *testing.T) *fakes.Lambda {
	t.Helper()
	l := newLambdaSettling(t)
	l.SetUpdateSettleReads(0)
	return l
}

// newLambdaSettling keeps the default behavior: an update leaves the function
// InProgress for one read.
func newLambdaSettling(t *testing.T) *fakes.Lambda {
	t.Helper()
	l := fakes.NewLambda(nil)
	_, err := l.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(fn),
		Runtime:      types.RuntimeProvidedal2023,
		Handler:      aws.String("bootstrap"),
		Role:         aws.String("arn:aws:iam::123456789012:role/r"),
		MemorySize:   aws.Int32(128),
		Timeout:      aws.Int32(10),
		Code:         &types.FunctionCode{ZipFile: []byte("v1")},
		Tags:         map[string]string{"service": "tracehttp"},
	})
	if err != nil {
		t.Fatalf("CreateFunction: %v", err)
	}
	return l
}

func latest(t *testing.T, l *fakes.Lambda) *types.FunctionConfiguration {
	t.Helper()
	out, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fn)})
	if err != nil {
		t.Fatalf("GetFunction: %v", err)
	}
	return out.Configuration
}

func setMemory(t *testing.T, l *fakes.Lambda, mem int32, rev *string) (*lambda.UpdateFunctionConfigurationOutput, error) {
	t.Helper()
	return l.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(fn), MemorySize: aws.Int32(mem), RevisionId: rev,
	})
}

func publish(t *testing.T, l *fakes.Lambda) string {
	t.Helper()
	out, err := l.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(fn)})
	if err != nil {
		t.Fatalf("PublishVersion: %v", err)
	}
	return aws.ToString(out.Version)
}

func isType[T error](err error) bool {
	var target T
	return errors.As(err, &target)
}

func TestLambdaCreateAndGet(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	out, err := l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fn)})
	if err != nil {
		t.Fatal(err)
	}
	c := out.Configuration
	if aws.ToString(c.Version) != "$LATEST" || aws.ToInt32(c.MemorySize) != 128 || aws.ToString(c.RevisionId) == "" {
		t.Fatalf("unexpected configuration: %+v", c)
	}
	if out.Tags["service"] != "tracehttp" {
		t.Fatalf("tags = %v", out.Tags)
	}
}

func TestLambdaCreateConflictAndNotFound(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	_, err := l.CreateFunction(t.Context(), &lambda.CreateFunctionInput{FunctionName: aws.String(fn)})
	if !isType[*types.ResourceConflictException](err) {
		t.Fatalf("duplicate create err = %v, want ResourceConflictException", err)
	}
	_, err = l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String("nope")})
	if !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("get missing err = %v, want ResourceNotFoundException", err)
	}
}

func TestLambdaRevisionIdChangesOnEveryModification(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	seen := map[string]bool{aws.ToString(latest(t, l).RevisionId): true}
	step := func(name string, f func() error) {
		t.Helper()
		if err := f(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rev := aws.ToString(latest(t, l).RevisionId)
		if seen[rev] {
			t.Fatalf("%s did not change RevisionId (%s)", name, rev)
		}
		seen[rev] = true
	}
	step("update code", func() error {
		_, err := l.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(fn), ZipFile: []byte("v2")})
		return err
	})
	step("update config", func() error { _, err := setMemory(t, l, 256, nil); return err })
	step("publish version", func() error { publish(t, l); return nil })
}

// The asynchronous invocation config is not known to move the RevisionId (the
// T0 run did not measure it), so the fake keeps it unchanged.
func TestLambdaRevisionIdUnchangedByEventInvokeConfig(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	before := aws.ToString(latest(t, l).RevisionId)
	if _, err := l.PutFunctionEventInvokeConfig(t.Context(), &lambda.PutFunctionEventInvokeConfigInput{FunctionName: aws.String(fn), MaximumRetryAttempts: aws.Int32(0)}); err != nil {
		t.Fatal(err)
	}
	if after := aws.ToString(latest(t, l).RevisionId); after != before {
		t.Fatalf("RevisionId changed %s -> %s", before, after)
	}
}

func TestLambdaRevisionIdMismatchIsRejectedAndNotApplied(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	stale := aws.String("stale-revision")
	before := latest(t, l)

	_, err := l.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(fn), ZipFile: []byte("v2"), RevisionId: stale})
	if !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("code err = %v", err)
	}
	_, err = setMemory(t, l, 512, stale)
	if !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("config err = %v", err)
	}
	_, err = l.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(fn), RevisionId: stale})
	if !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("publish err = %v", err)
	}
	after := latest(t, l)
	if aws.ToString(after.RevisionId) != aws.ToString(before.RevisionId) || aws.ToInt32(after.MemorySize) != 128 || aws.ToString(after.CodeSha256) != aws.ToString(before.CodeSha256) {
		t.Fatalf("a rejected call changed the function: %+v -> %+v", before, after)
	}
	vs, err := l.ListVersionsByFunction(ctx, &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn)})
	if err != nil || len(vs.Versions) != 1 {
		t.Fatalf("versions = %d, err = %v; want only $LATEST", len(vs.Versions), err)
	}
}

func TestLambdaRevisionIdMatchIsAccepted(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	if _, err := setMemory(t, l, 512, latest(t, l).RevisionId); err != nil {
		t.Fatalf("matching RevisionId rejected: %v", err)
	}
	if got := aws.ToInt32(latest(t, l).MemorySize); got != 512 {
		t.Fatalf("memory = %d", got)
	}
}

func TestLambdaUpdateConfigurationPartial(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	_, err := l.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(fn),
		Environment:  &types.Environment{Variables: map[string]string{"VAR_A": "1"}},
		Layers:       []string{"arn:aws:lambda:us-east-1:1:layer:x:1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := latest(t, l)
	if c.Environment.Variables["VAR_A"] != "1" || len(c.Layers) != 1 || aws.ToInt32(c.Timeout) != 10 || aws.ToString(c.Handler) != "bootstrap" {
		t.Fatalf("partial update wrong: %+v", c)
	}
}

// The VPC placement of a function is kept on create and on update, and a configuration update
// that does not mention it leaves it alone.
func TestLambdaVPCConfigIsKept(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	vpc := &types.VpcConfig{SubnetIds: []string{"subnet-1", "subnet-2"}, SecurityGroupIds: []string{"sg-1"}}
	if _, err := l.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fn), VpcConfig: vpc}); err != nil {
		t.Fatal(err)
	}
	if c := latest(t, l); c.VpcConfig == nil || len(c.VpcConfig.SubnetIds) != 2 || c.VpcConfig.SecurityGroupIds[0] != "sg-1" {
		t.Fatalf("VPC after update = %+v", c.VpcConfig)
	}
	if _, err := setMemory(t, l, 512, nil); err != nil {
		t.Fatal(err)
	}
	if c := latest(t, l); c.VpcConfig == nil || len(c.VpcConfig.SubnetIds) != 2 {
		t.Fatalf("an update of the memory changed the VPC: %+v", c.VpcConfig)
	}
	created := newLambda(t)
	if _, err := created.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String("other"), Runtime: types.RuntimeProvidedal2023, Handler: aws.String("bootstrap"), Role: aws.String("arn:aws:iam::1:role/r"),
		Code: &types.FunctionCode{ZipFile: []byte("x")}, VpcConfig: vpc,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := created.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String("other")})
	if err != nil || got.Configuration.VpcConfig == nil || got.Configuration.VpcConfig.SecurityGroupIds[0] != "sg-1" {
		t.Fatalf("VPC after create = %+v (%v)", got.Configuration.VpcConfig, err)
	}
}

func TestLambdaPublishVersions(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	if v := publish(t, l); v != "1" {
		t.Fatalf("first version = %s", v)
	}
	if v := publish(t, l); v != "1" {
		t.Fatalf("publishing without changes must return the existing version, got %s", v)
	}
	if _, err := setMemory(t, l, 256, nil); err != nil {
		t.Fatal(err)
	}
	if v := publish(t, l); v != "2" {
		t.Fatalf("second version = %s", v)
	}
	// Versions are immutable: a later change to $LATEST does not touch them.
	if _, err := setMemory(t, l, 1024, nil); err != nil {
		t.Fatal(err)
	}
	v1, err := l.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(fn), Qualifier: aws.String("1")})
	if err != nil || aws.ToInt32(v1.Configuration.MemorySize) != 128 || aws.ToString(v1.Configuration.Version) != "1" {
		t.Fatalf("version 1 = %+v, err = %v", v1, err)
	}
	vs, err := l.ListVersionsByFunction(ctx, &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn)})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range vs.Versions {
		got = append(got, aws.ToString(v.Version))
	}
	if len(got) != 3 || got[0] != "$LATEST" || got[1] != "1" || got[2] != "2" {
		t.Fatalf("versions = %v", got)
	}
}

func TestLambdaPublishOnCodeUpdate(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	out, err := l.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(fn), ZipFile: []byte("v2"), Publish: true})
	if err != nil || aws.ToString(out.Version) != "1" {
		t.Fatalf("version = %q, err = %v", aws.ToString(out.Version), err)
	}
}

func TestLambdaAliasLifecycleAndRevision(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	publish(t, l)
	if _, err := setMemory(t, l, 256, nil); err != nil {
		t.Fatal(err)
	}
	publish(t, l)

	created, err := l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("1")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("1")})
	if !isType[*types.ResourceConflictException](err) {
		t.Fatalf("duplicate alias err = %v", err)
	}
	_, err = l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("x"), FunctionVersion: aws.String("9")})
	if !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("alias to missing version err = %v", err)
	}

	_, err = l.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("2"), RevisionId: aws.String("stale")})
	if !isType[*types.PreconditionFailedException](err) {
		t.Fatalf("stale alias update err = %v", err)
	}
	got, _ := l.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(fn), Name: aws.String("live")})
	if aws.ToString(got.FunctionVersion) != "1" {
		t.Fatal("a rejected UpdateAlias moved the alias")
	}

	upd, err := l.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("2"), RevisionId: created.RevisionId})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(upd.RevisionId) == aws.ToString(created.RevisionId) || aws.ToString(upd.FunctionVersion) != "2" {
		t.Fatalf("alias update: %+v (created rev %s)", upd, aws.ToString(created.RevisionId))
	}
}

func TestLambdaAliasRouting(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	publish(t, l)
	if _, err := setMemory(t, l, 256, nil); err != nil {
		t.Fatal(err)
	}
	publish(t, l)
	_, err := l.CreateAlias(ctx, &lambda.CreateAliasInput{
		FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("1"),
		RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"2": 0.25}},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := l.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(fn), Name: aws.String("live")})
	if a.RoutingConfig.AdditionalVersionWeights["2"] != 0.25 {
		t.Fatalf("routing = %+v", a.RoutingConfig)
	}
	for roll, want := range map[float64]string{0.0: "2", 0.24: "2", 0.25: "1", 0.99: "1"} {
		got, err := l.RouteInvocation(fn, "live", roll)
		if err != nil || got != want {
			t.Fatalf("roll %v -> %q (err %v), want %q", roll, got, err, want)
		}
	}
	// Clearing the routing config sends everything to the primary version.
	if _, err := l.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), RoutingConfig: &types.AliasRoutingConfiguration{}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.RouteInvocation(fn, "live", 0); got != "1" {
		t.Fatalf("after clearing routing got %q", got)
	}
	// GetFunction through the alias resolves to its version.
	out, err := l.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(fn), Qualifier: aws.String("live")})
	if err != nil || aws.ToString(out.Configuration.Version) != "1" {
		t.Fatalf("get via alias: %+v, %v", out, err)
	}
}

func TestLambdaReservedConcurrency(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	got, err := l.GetFunctionConcurrency(ctx, &lambda.GetFunctionConcurrencyInput{FunctionName: aws.String(fn)})
	if err != nil || got.ReservedConcurrentExecutions != nil {
		t.Fatalf("unset reserved = %v, %v", got, err)
	}
	if _, err := l.PutFunctionConcurrency(ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String(fn), ReservedConcurrentExecutions: aws.Int32(7)}); err != nil {
		t.Fatal(err)
	}
	got, _ = l.GetFunctionConcurrency(ctx, &lambda.GetFunctionConcurrencyInput{FunctionName: aws.String(fn)})
	if aws.ToInt32(got.ReservedConcurrentExecutions) != 7 {
		t.Fatalf("reserved = %v", got.ReservedConcurrentExecutions)
	}
	if aws.ToInt32(mustGet(t, l, "").Concurrency.ReservedConcurrentExecutions) != 7 {
		t.Fatal("GetFunction must report reserved concurrency")
	}
	if _, err := l.DeleteFunctionConcurrency(ctx, &lambda.DeleteFunctionConcurrencyInput{FunctionName: aws.String(fn)}); err != nil {
		t.Fatal(err)
	}
	got, _ = l.GetFunctionConcurrency(ctx, &lambda.GetFunctionConcurrencyInput{FunctionName: aws.String(fn)})
	if got.ReservedConcurrentExecutions != nil {
		t.Fatal("reserved concurrency not removed")
	}
}

func mustGet(t *testing.T, l *fakes.Lambda, q string) *lambda.GetFunctionOutput {
	t.Helper()
	in := &lambda.GetFunctionInput{FunctionName: aws.String(fn)}
	if q != "" {
		in.Qualifier = aws.String(q)
	}
	out, err := l.GetFunction(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLambdaProvisionedConcurrency(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	publish(t, l)
	if _, err := l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("1")}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []*string{nil, aws.String("$LATEST")} {
		_, err := l.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: q, ProvisionedConcurrentExecutions: aws.Int32(2)})
		if !isType[*types.InvalidParameterValueException](err) {
			t.Fatalf("qualifier %v err = %v, want InvalidParameterValueException", q, err)
		}
	}
	_, err := l.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("live")})
	if !isType[*types.ProvisionedConcurrencyConfigNotFoundException](err) {
		t.Fatalf("unset provisioned err = %v", err)
	}
	if _, err := l.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(3)}); err != nil {
		t.Fatal(err)
	}
	got, err := l.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("live")})
	if err != nil || aws.ToInt32(got.RequestedProvisionedConcurrentExecutions) != 3 || got.Status != types.ProvisionedConcurrencyStatusEnumReady {
		t.Fatalf("provisioned = %+v, %v", got, err)
	}
	if _, err := l.DeleteProvisionedConcurrencyConfig(ctx, &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("live")}); err != nil {
		t.Fatal(err)
	}
	_, err = l.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(fn), Qualifier: aws.String("live")})
	if !isType[*types.ProvisionedConcurrencyConfigNotFoundException](err) {
		t.Fatalf("after delete err = %v", err)
	}
}

func TestLambdaAsyncInvokeConfig(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	_, err := l.GetFunctionEventInvokeConfig(ctx, &lambda.GetFunctionEventInvokeConfigInput{FunctionName: aws.String(fn)})
	if !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("unset err = %v", err)
	}
	_, err = l.PutFunctionEventInvokeConfig(ctx, &lambda.PutFunctionEventInvokeConfigInput{FunctionName: aws.String(fn), MaximumRetryAttempts: aws.Int32(1), MaximumEventAgeInSeconds: aws.Int32(600)})
	if err != nil {
		t.Fatal(err)
	}
	got, err := l.GetFunctionEventInvokeConfig(ctx, &lambda.GetFunctionEventInvokeConfigInput{FunctionName: aws.String(fn)})
	if err != nil || aws.ToInt32(got.MaximumRetryAttempts) != 1 || aws.ToInt32(got.MaximumEventAgeInSeconds) != 600 {
		t.Fatalf("config = %+v, %v", got, err)
	}
	if _, err := l.DeleteFunctionEventInvokeConfig(ctx, &lambda.DeleteFunctionEventInvokeConfigInput{FunctionName: aws.String(fn)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.GetFunctionEventInvokeConfig(ctx, &lambda.GetFunctionEventInvokeConfigInput{FunctionName: aws.String(fn)}); !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("after delete err = %v", err)
	}
}

func TestLambdaTags(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	arn := aws.String(fakes.FunctionARN(fn))
	if _, err := l.TagResource(ctx, &lambda.TagResourceInput{Resource: arn, Tags: map[string]string{"env": "dev", "service": "x"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.UntagResource(ctx, &lambda.UntagResourceInput{Resource: arn, TagKeys: []string{"env"}}); err != nil {
		t.Fatal(err)
	}
	got, err := l.ListTags(ctx, &lambda.ListTagsInput{Resource: arn})
	if err != nil || len(got.Tags) != 1 || got.Tags["service"] != "x" {
		t.Fatalf("tags = %v, %v", got.Tags, err)
	}
	_, err = l.ListTags(ctx, &lambda.ListTagsInput{Resource: aws.String(fakes.FunctionARN("nope"))})
	if !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("tags of missing function err = %v", err)
	}
}

func TestLambdaDeleteFunctionAndVersion(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	publish(t, l)
	if _, err := l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String("1")}); err != nil {
		t.Fatal(err)
	}
	_, err := l.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(fn), Qualifier: aws.String("1")})
	if !isType[*types.ResourceConflictException](err) {
		t.Fatalf("deleting an aliased version err = %v", err)
	}
	if _, err := l.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(fn)}); err != nil {
		t.Fatal(err)
	}
	_, err = l.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(fn)})
	if !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("after delete err = %v", err)
	}
	_, err = l.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(fn)})
	if !isType[*types.ResourceNotFoundException](err) {
		t.Fatalf("second delete err = %v", err)
	}
}

func TestLambdaLostResponseAppliesTheChange(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	l.LoseResponse("UpdateFunctionConfiguration", 1)
	out, err := setMemory(t, l, 512, nil)
	if !errors.Is(err, fakes.ErrResponseLost) || out != nil {
		t.Fatalf("out = %v, err = %v; want nil and ErrResponseLost", out, err)
	}
	if got := aws.ToInt32(latest(t, l).MemorySize); got != 512 {
		t.Fatalf("the change was not applied (memory %d)", got)
	}
	// Only one response is lost; the next call behaves normally.
	if _, err := setMemory(t, l, 1024, nil); err != nil {
		t.Fatalf("second call: %v", err)
	}
	// Other methods are not affected.
	l.LoseResponse("PublishVersion", 1)
	if _, err := l.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(fn)}); !errors.Is(err, fakes.ErrResponseLost) {
		t.Fatalf("publish err = %v", err)
	}
	vs, _ := l.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn)})
	if len(vs.Versions) != 2 {
		t.Fatalf("lost-response publish did not create the version: %d versions", len(vs.Versions))
	}
}

func TestLambdaRejectNextDoesNotApply(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	boom := errors.New("throttled")
	l.RejectNext("UpdateFunctionConfiguration", boom)
	if _, err := setMemory(t, l, 512, nil); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if got := aws.ToInt32(latest(t, l).MemorySize); got != 128 {
		t.Fatalf("rejected call was applied (memory %d)", got)
	}
	if _, err := setMemory(t, l, 512, nil); err != nil {
		t.Fatalf("rejection must be one-shot: %v", err)
	}
}

func TestLambdaCallCounts(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	latest(t, l)
	latest(t, l)
	if got := l.CallCount("GetFunction"); got != 2 {
		t.Fatalf("GetFunction calls = %d", got)
	}
	if got := l.CallCount("CreateFunction"); got != 1 {
		t.Fatalf("CreateFunction calls = %d", got)
	}
}

func TestLambdaIsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = setMemory(t, l, int32(128+i), nil)
			_, _ = l.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fn)})
		}()
	}
	wg.Wait()
}

func TestLambdaConcurrentWritersWithSameRevisionOnlyOneWins(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	rev := latest(t, l).RevisionId
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := setMemory(t, l, int32(200+i), rev); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d writers won with the same RevisionId, want 1", wins)
	}
}

// MEASURED on AWS (T0): GetFunction without a qualifier carries the tags and the reserved
// concurrency; with Qualifier = a version or an alias it carries NEITHER.
func TestLambdaGetFunctionTagsAndConcurrencyOnlyWithoutQualifier(t *testing.T) {
	t.Parallel()
	l := newLambda(t)
	ctx := t.Context()
	v := publish(t, l)
	if _, err := l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: aws.String(v)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.TagResource(ctx, &lambda.TagResourceInput{Resource: aws.String(fakes.FunctionARN(fn)), Tags: map[string]string{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PutFunctionConcurrency(ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String(fn), ReservedConcurrentExecutions: aws.Int32(3)}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"", v, "live"} {
		out, err := l.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(fn), Qualifier: aws.String(q)})
		if err != nil {
			t.Fatal(err)
		}
		has := out.Tags["k"] == "v" && out.Concurrency != nil && aws.ToInt32(out.Concurrency.ReservedConcurrentExecutions) == 3
		none := len(out.Tags) == 0 && out.Concurrency == nil
		if (q == "" && !has) || (q != "" && !none) {
			t.Errorf("qualifier %q: tags %v concurrency %v", q, out.Tags, out.Concurrency)
		}
	}
}
