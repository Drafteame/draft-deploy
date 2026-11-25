package run_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const cfnTag = "aws:cloudformation:stack-name"

func newLambda(t *testing.T, fns map[string]map[string]string) *fakes.Lambda {
	t.Helper()
	l := fakes.NewLambda(nil)
	for name, tags := range fns {
		if _, err := l.CreateFunction(t.Context(), &lambda.CreateFunctionInput{FunctionName: aws.String(name), Tags: tags}); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

// errLambda lets a test make GetFunction fail; the B1 fake would also do it
// with RejectNext, this wrapper also counts calls.
type errLambda struct {
	awsapi.LambdaReader
	err     error // GetFunction
	tagsErr error // ListTags
	calls   atomic.Int32
}

func (e *errLambda) ListTags(ctx context.Context, in *lambda.ListTagsInput, opts ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	if e.tagsErr != nil {
		return nil, e.tagsErr
	}
	return e.LambdaReader.ListTags(ctx, in, opts...)
}

// getOnlyLambda makes GetFunction report tags but ListTags report none, to prove
// that the tags are read with ListTags and not from GetFunction.

func (e *errLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	e.calls.Add(1)
	if e.err != nil {
		return nil, e.err
	}
	return e.LambdaReader.GetFunction(ctx, in, opts...)
}

func TestFunctionsManagedByStackAreRefused(t *testing.T) {
	t.Parallel()
	l := newLambda(t, map[string]map[string]string{
		"platform-test-dev-http": {cfnTag: "custom-stack-name", "team": "x"},
	})
	cfn := fakes.NewCloudFormation()
	cfn.AddStack("custom-stack-name", cfntypes.StackStatusUpdateComplete)
	err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"platform-test-dev-http"})
	if !errors.Is(err, run.ErrStackExists) || errors.Is(err, run.ErrStackUnverified) {
		t.Fatalf("err = %v", err)
	}
	var se *run.StackExistsError
	if !errors.As(err, &se) || se.Name != "custom-stack-name" || se.Function != "platform-test-dev-http" || se.Status != "UPDATE_COMPLETE" {
		t.Fatalf("typed = %+v", se)
	}
	for _, want := range []string{"custom-stack-name", "platform-test-dev-http", "runbook-serverless-onboarding.md"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("message %q lacks %q", err.Error(), want)
		}
	}
}

func TestFunctionsWithoutStackTagPass(t *testing.T) {
	t.Parallel()
	l := newLambda(t, map[string]map[string]string{
		"a": nil,
		"b": {"team": "payments", "ManagedBy": "draft-deploy", "cloudformation:stack-name": "not-the-aws-tag"},
	})
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, fakes.NewCloudFormation(), []string{"a", "b"}); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestFunctionsMissingDoNotCount(t *testing.T) {
	t.Parallel()
	l := newLambda(t, nil)
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, fakes.NewCloudFormation(), []string{"does-not-exist"}); err != nil {
		t.Fatalf("a function that does not exist is not managed: %v", err)
	}
}

func TestFunctionsOneManagedAmongMany(t *testing.T) {
	t.Parallel()
	l := newLambda(t, map[string]map[string]string{
		"a": nil,
		"b": {cfnTag: "svc-dev"},
		"c": {"team": "x"},
	})
	cfn := fakes.NewCloudFormation()
	cfn.AddStack("svc-dev", cfntypes.StackStatusCreateComplete)
	err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a", "missing", "b", "c"})
	var se *run.StackExistsError
	if !errors.As(err, &se) || se.Name != "svc-dev" || !strings.Contains(err.Error(), `"b"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestFunctionsFailClosed(t *testing.T) {
	t.Parallel()
	cases := map[string]error{
		"access denied": apiErr("AccessDeniedException", "not allowed"),
		"throttling":    &types.TooManyRequestsException{Message: aws.String("slow down")},
		"5xx":           &types.ServiceException{Message: aws.String("boom")},
		"wrapped denied": &smithy.OperationError{ServiceID: "Lambda", OperationName: "GetFunction",
			Err: apiErr("AccessDeniedException", "not allowed")},
		"context canceled": context.Canceled,
	}
	for name, cause := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := &errLambda{LambdaReader: newLambda(t, map[string]map[string]string{"a": nil}), err: cause}
			err := run.CheckFunctionsNotManagedByStack(t.Context(), l, fakes.NewCloudFormation(), []string{"a"})
			if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) || !errors.Is(err, cause) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestFunctionsMissingWrappedInOperationErrorDoesNotCount(t *testing.T) {
	t.Parallel()
	nf := &smithy.OperationError{ServiceID: "Lambda", OperationName: "GetFunction",
		Err: &types.ResourceNotFoundException{Message: aws.String("Function not found")}}
	l := &errLambda{LambdaReader: newLambda(t, nil), err: nf}
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, fakes.NewCloudFormation(), []string{"gone"}); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestFunctionsEmptyInputIsAnError(t *testing.T) {
	t.Parallel()
	for name, in := range map[string][]string{"nil": nil, "empty": {}, "blank name": {"a", " "}} {
		l := &errLambda{LambdaReader: newLambda(t, map[string]map[string]string{"a": nil})}
		err := run.CheckFunctionsNotManagedByStack(t.Context(), l, fakes.NewCloudFormation(), in)
		if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if l.calls.Load() != 0 {
			t.Fatalf("%s: Lambda was called", name)
		}
	}
}

func TestFunctionsCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := run.CheckFunctionsNotManagedByStack(ctx, newLambda(t, map[string]map[string]string{"a": nil}), fakes.NewCloudFormation(), []string{"a"})
	if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestFunctionsOrphanTagAfterMigrationPasses(t *testing.T) {
	t.Parallel()
	// The post-migration case: retained Lambdas keep the tag, the stack is gone.
	l := newLambda(t, map[string]map[string]string{"a": {cfnTag: "platform-test-dev"}, "b": {cfnTag: "platform-test-dev"}})
	cfn := fakes.NewCloudFormation()
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a", "b"}); err != nil {
		t.Fatalf("orphan tag must not refuse: %v", err)
	}
	cfn.AddStack("platform-test-dev", cfntypes.StackStatusDeleteComplete)
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a"}); err != nil {
		t.Fatalf("DELETE_COMPLETE stack must not refuse: %v", err)
	}
}

func TestFunctionsTagResolveFailsClosed(t *testing.T) {
	t.Parallel()
	causes := map[string]error{
		"access denied":    apiErr("AccessDenied", "nope"),
		"throttling":       apiErr("Throttling", "Rate exceeded"),
		"other validation": apiErr("ValidationError", "bad stack name"),
		"other stack gone": apiErr("ValidationError", "Stack with id other does not exist"),
	}
	for name, cause := range causes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLambda(t, map[string]map[string]string{"a": {cfnTag: "svc-dev"}})
			cfn := &failingCFN{inner: fakes.NewCloudFormation(), err: cause}
			err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a"})
			if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestFunctionsTagResolveUnexpectedListFailsClosed(t *testing.T) {
	t.Parallel()
	l := newLambda(t, map[string]map[string]string{"a": {cfnTag: "svc-dev"}})
	cfn := &failingCFN{inner: fakes.NewCloudFormation(), out: &cloudformation.DescribeStacksOutput{}}
	err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a"})
	if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) {
		t.Fatalf("err = %v", err)
	}
}

func TestFunctionsSameStackIsQueriedOnce(t *testing.T) {
	t.Parallel()
	l := newLambda(t, map[string]map[string]string{"a": {cfnTag: "gone-dev"}, "b": {cfnTag: "gone-dev"}, "c": {cfnTag: "other-gone"}})
	cfn := &failingCFN{inner: fakes.NewCloudFormation()}
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a", "b", "c"}); err != nil {
		t.Fatal(err)
	}
	if got := cfn.calls.Load(); got != 2 {
		t.Fatalf("DescribeStacks calls = %d, want 2 (one per distinct stack)", got)
	}
	// Same live stack on several functions: also one query.
	live := fakes.NewCloudFormation()
	live.AddStack("live-dev", cfntypes.StackStatusUpdateComplete)
	cfn2 := &failingCFN{inner: live}
	l2 := newLambda(t, map[string]map[string]string{"a": {cfnTag: "live-dev"}, "b": {cfnTag: "live-dev"}})
	err := run.CheckFunctionsNotManagedByStack(t.Context(), l2, cfn2, []string{"a", "b"})
	if !errors.Is(err, run.ErrStackExists) || cfn2.calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d", err, cfn2.calls.Load())
	}
}

func TestFunctionsOrphanTagAndLiveTag(t *testing.T) {
	t.Parallel()
	l := newLambda(t, map[string]map[string]string{"a": {cfnTag: "old-dev"}, "b": {cfnTag: "live-dev"}})
	cfn := fakes.NewCloudFormation()
	cfn.AddStack("live-dev", cfntypes.StackStatusCreateComplete)
	err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a", "b"})
	var se *run.StackExistsError
	if !errors.As(err, &se) || se.Name != "live-dev" || se.Function != "b" || !errors.Is(err, run.ErrStackExists) {
		t.Fatalf("err = %v", err)
	}
}

func TestFunctionsEmptyTagFailsClosed(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"", "   "} {
		l := newLambda(t, map[string]map[string]string{"a": {cfnTag: v}})
		cfn := &failingCFN{inner: fakes.NewCloudFormation()}
		err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a"})
		if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) {
			t.Fatalf("tag %q: err = %v", v, err)
		}
		if cfn.calls.Load() != 0 {
			t.Fatalf("tag %q: CloudFormation was called", v)
		}
	}
}

func TestFunctionsListTagsAccessDeniedFailsClosed(t *testing.T) {
	t.Parallel()
	// Without lambda:ListTags the tags are invisible: that must not read as "no tag".
	for name, cause := range map[string]error{
		"access denied": apiErr("AccessDeniedException", "not authorized to perform: lambda:ListTags"),
		"wrapped": &smithy.OperationError{ServiceID: "Lambda", OperationName: "ListTags",
			Err: apiErr("AccessDeniedException", "nope")},
		"throttling": &types.TooManyRequestsException{Message: aws.String("slow")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := &errLambda{LambdaReader: newLambda(t, map[string]map[string]string{"a": {cfnTag: "svc-dev"}}), tagsErr: cause}
			err := run.CheckFunctionsNotManagedByStack(t.Context(), l, fakes.NewCloudFormation(), []string{"a"})
			if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) || !errors.Is(err, cause) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestFunctionsReallyEmptyTagsPass(t *testing.T) {
	t.Parallel()
	l := newLambda(t, map[string]map[string]string{"a": {}, "b": nil})
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, fakes.NewCloudFormation(), []string{"a", "b"}); err != nil {
		t.Fatalf("err = %v", err)
	}
}

const (
	stackARN   = "arn:aws:cloudformation:us-east-2:123456789012:stack/svc-dev/8a1b2c3d-0000-1111-2222-333344445555"
	stackIDTag = "aws:cloudformation:stack-id"
	otherARN   = "arn:aws:cloudformation:us-east-2:123456789012:stack/other-dev/8a1b2c3d-0000-1111-2222-333344445555"
)

// liveByID answers DescribeStacks for the stack ARN like AWS does.
func liveByID(status cfntypes.StackStatus) *failingCFN {
	return &failingCFN{inner: fakes.NewCloudFormation(), out: &cloudformation.DescribeStacksOutput{Stacks: []cfntypes.Stack{
		{StackName: aws.String("svc-dev"), StackId: aws.String(stackARN), StackStatus: status},
	}}}
}

func TestFunctionsStackIDOnlyIsResolved(t *testing.T) {
	t.Parallel()
	l := newLambda(t, map[string]map[string]string{"a": {stackIDTag: stackARN}})
	err := run.CheckFunctionsNotManagedByStack(t.Context(), l, liveByID(cfntypes.StackStatusUpdateComplete), []string{"a"})
	var se *run.StackExistsError
	if !errors.As(err, &se) || se.Function != "a" || !errors.Is(err, run.ErrStackExists) {
		t.Fatalf("err = %v", err)
	}
	// Orphan: the stack by id is gone.
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, fakes.NewCloudFormation(), []string{"a"}); err != nil {
		t.Fatalf("orphan stack-id must pass: %v", err)
	}
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, liveByID(cfntypes.StackStatusDeleteComplete), []string{"a"}); err != nil {
		t.Fatalf("DELETE_COMPLETE by id must pass: %v", err)
	}
}

func TestFunctionsBothTagsConsistent(t *testing.T) {
	t.Parallel()
	l := newLambda(t, map[string]map[string]string{"a": {cfnTag: "svc-dev", stackIDTag: stackARN}})
	cfn := fakes.NewCloudFormation()
	cfn.AddStack("svc-dev", cfntypes.StackStatusCreateComplete)
	err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a"})
	var se *run.StackExistsError
	if !errors.As(err, &se) || se.Name != "svc-dev" {
		t.Fatalf("name wins over id: %v", err)
	}
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, fakes.NewCloudFormation(), []string{"a"}); err != nil {
		t.Fatalf("orphan with both tags must pass: %v", err)
	}
}

func TestFunctionsContradictingTagsFailClosed(t *testing.T) {
	t.Parallel()
	for name, tags := range map[string]map[string]string{
		"different stack":   {cfnTag: "svc-dev", stackIDTag: otherARN},
		"malformed id":      {cfnTag: "svc-dev", stackIDTag: "not-an-arn"},
		"empty id":          {cfnTag: "svc-dev", stackIDTag: ""},
		"empty id only":     {stackIDTag: "  "},
		"empty name, id ok": {cfnTag: "", stackIDTag: stackARN},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLambda(t, map[string]map[string]string{"a": tags})
			cfn := fakes.NewCloudFormation()
			cfn.AddStack("svc-dev", cfntypes.StackStatusCreateComplete)
			err := run.CheckFunctionsNotManagedByStack(t.Context(), l, cfn, []string{"a"})
			if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
