package run_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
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
	err   error
	calls atomic.Int32
}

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
	err := run.CheckFunctionsNotManagedByStack(t.Context(), l, []string{"platform-test-dev-http"})
	if !errors.Is(err, run.ErrStackExists) || errors.Is(err, run.ErrStackUnverified) {
		t.Fatalf("err = %v", err)
	}
	var se *run.StackExistsError
	if !errors.As(err, &se) || se.Name != "custom-stack-name" {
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
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, []string{"a", "b"}); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestFunctionsMissingDoNotCount(t *testing.T) {
	t.Parallel()
	l := newLambda(t, nil)
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, []string{"does-not-exist"}); err != nil {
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
	err := run.CheckFunctionsNotManagedByStack(t.Context(), l, []string{"a", "missing", "b", "c"})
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
			err := run.CheckFunctionsNotManagedByStack(t.Context(), l, []string{"a"})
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
	if err := run.CheckFunctionsNotManagedByStack(t.Context(), l, []string{"gone"}); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestFunctionsEmptyInputIsAnError(t *testing.T) {
	t.Parallel()
	for name, in := range map[string][]string{"nil": nil, "empty": {}, "blank name": {"a", " "}} {
		l := &errLambda{LambdaReader: newLambda(t, map[string]map[string]string{"a": nil})}
		err := run.CheckFunctionsNotManagedByStack(t.Context(), l, in)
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
	err := run.CheckFunctionsNotManagedByStack(ctx, newLambda(t, map[string]map[string]string{"a": nil}), []string{"a"})
	if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
