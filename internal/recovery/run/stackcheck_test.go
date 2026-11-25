package run_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

var _ awsapi.CloudFormation = (*failingCFN)(nil)

// failingCFN wraps a CloudFormation and lets a test replace the answer. The B1
// fake only models "exists / does not exist", so faults live here.
type failingCFN struct {
	inner awsapi.CloudFormation
	err   error
	out   *cloudformation.DescribeStacksOutput
	calls atomic.Int32
}

func (f *failingCFN) DescribeStacks(ctx context.Context, in *cloudformation.DescribeStacksInput, opts ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	if f.out != nil {
		return f.out, nil
	}
	return f.inner.DescribeStacks(ctx, in, opts...)
}

func apiErr(code, msg string) error {
	return &smithy.GenericAPIError{Code: code, Message: msg, Fault: smithy.FaultClient}
}

const stack = "platform-test-dev"

func TestOnboardRefusesWhenStackExists(t *testing.T) {
	t.Parallel()
	var statuses []types.StackStatus
	for _, st := range types.StackStatus("").Values() {
		if st != types.StackStatusDeleteComplete {
			statuses = append(statuses, st)
		}
	}
	if len(statuses) < 20 {
		t.Fatalf("expected the SDK to list all stack statuses, got %d", len(statuses))
	}
	for _, st := range statuses {
		t.Run(string(st), func(t *testing.T) {
			t.Parallel()
			cfn := fakes.NewCloudFormation()
			cfn.AddStack(stack, st)
			err := run.CheckNoStack(t.Context(), cfn, stack)
			if !errors.Is(err, run.ErrStackExists) {
				t.Fatalf("err = %v, want ErrStackExists", err)
			}
			if errors.Is(err, run.ErrStackUnverified) {
				t.Fatalf("a stack that exists must not be reported as unverified: %v", err)
			}
			var se *run.StackExistsError
			if !errors.As(err, &se) || se.Name != stack || se.Status != string(st) {
				t.Fatalf("typed error = %+v", se)
			}
			for _, want := range []string{stack, string(st), "runbook-serverless-onboarding.md"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("message %q lacks %q", err.Error(), want)
				}
			}
		})
	}
}

func TestOnboardPassesWhenStackMissing(t *testing.T) {
	t.Parallel()
	cfn := fakes.NewCloudFormation()
	cfn.AddStack("other-dev", types.StackStatusCreateComplete)
	if err := run.CheckNoStack(t.Context(), cfn, stack); err != nil {
		t.Fatalf("missing stack must pass: %v", err)
	}
}

func TestOnboardPassesAfterStackRemoved(t *testing.T) {
	t.Parallel()
	cfn := fakes.NewCloudFormation()
	cfn.AddStack(stack, types.StackStatusCreateComplete)
	cfn.RemoveStack(stack)
	if err := run.CheckNoStack(t.Context(), cfn, stack); err != nil {
		t.Fatalf("removed stack must pass: %v", err)
	}
}

func TestOnboardPassesWhenStackDeleteComplete(t *testing.T) {
	t.Parallel()
	cfn := fakes.NewCloudFormation()
	cfn.AddStack(stack, types.StackStatusDeleteComplete)
	if err := run.CheckNoStack(t.Context(), cfn, stack); err != nil {
		t.Fatalf("DELETE_COMPLETE must pass: %v", err)
	}
}

func TestOnboardFailsClosedOnCloudFormationErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]error{
		"access denied":           apiErr("AccessDenied", "User is not authorized to perform: cloudformation:DescribeStacks"),
		"throttling":              apiErr("Throttling", "Rate exceeded"),
		"server error":            apiErr("InternalFailure", "500"),
		"other validation error":  apiErr("ValidationError", "1 validation error detected: Value at 'stackName' failed to satisfy constraint"),
		"plain error":             errors.New("connection reset by peer"),
		"context canceled":        context.Canceled,
		"deadline exceeded":       context.DeadlineExceeded,
		"does not exist but code": apiErr("AccessDenied", "Stack with id "+stack+" does not exist"),
		"validation, other stack": apiErr("ValidationError", "Stack with id someone-else does not exist"),
		"validation, loose text":  apiErr("ValidationError", "Parameter does not exist for stack "+stack),
		"validation, no prefix":   apiErr("ValidationError", stack+" does not exist"),
		"validation, suffix":      apiErr("ValidationError", "Stack with id "+stack+" does not exist anymore"),
	}
	for name, cause := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfn := &failingCFN{inner: fakes.NewCloudFormation(), err: cause}
			err := run.CheckNoStack(t.Context(), cfn, stack)
			if err == nil {
				t.Fatal("must fail closed")
			}
			if errors.Is(err, run.ErrStackExists) {
				t.Fatalf("unverifiable must not be ErrStackExists: %v", err)
			}
			if !errors.Is(err, run.ErrStackUnverified) {
				t.Fatalf("want ErrStackUnverified: %v", err)
			}
			if !errors.Is(err, cause) {
				t.Fatalf("cause not wrapped: %v", err)
			}
		})
	}
}

func TestOnboardFailsClosedWhenContextAlreadyCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfn := fakes.NewCloudFormation() // fake ignores ctx: the check itself must not pass
	err := run.CheckNoStack(ctx, cfn, stack)
	if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestOnboardFailsClosedOnUnexpectedResponses(t *testing.T) {
	t.Parallel()
	cases := map[string]*cloudformation.DescribeStacksOutput{
		"empty list": {},
		"other stack": {Stacks: []types.Stack{
			{StackName: aws.String("someone-else"), StackStatus: types.StackStatusCreateComplete},
		}},
		"empty status": {Stacks: []types.Stack{{StackName: aws.String(stack)}}},
		"two stacks": {Stacks: []types.Stack{
			{StackName: aws.String(stack), StackStatus: types.StackStatusDeleteComplete},
			{StackName: aws.String(stack), StackStatus: types.StackStatusCreateComplete},
		}},
	}
	for name, out := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfn := &failingCFN{inner: fakes.NewCloudFormation(), out: out}
			err := run.CheckNoStack(t.Context(), cfn, stack)
			if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestOnboardRejectsEmptyNameWithoutCalling(t *testing.T) {
	t.Parallel()
	// An empty StackName would make DescribeStacks list every stack.
	for _, name := range []string{"", "   "} {
		cfn := &failingCFN{inner: fakes.NewCloudFormation()}
		err := run.CheckNoStack(t.Context(), cfn, name)
		if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) {
			t.Fatalf("name %q: err = %v", name, err)
		}
		if cfn.calls.Load() != 0 {
			t.Fatalf("name %q: CloudFormation was called", name)
		}
	}
}

func TestOnboardDoesNotPassOtherStacksStatus(t *testing.T) {
	t.Parallel()
	cfn := fakes.NewCloudFormation()
	cfn.AddStack("platform-test-prod", types.StackStatusCreateComplete)
	if err := run.CheckNoStack(t.Context(), cfn, stack); err != nil {
		t.Fatalf("another stage's stack must not block dev: %v", err)
	}
	if err := run.CheckNoStack(t.Context(), cfn, "platform-test-prod"); !errors.Is(err, run.ErrStackExists) {
		t.Fatalf("err = %v", err)
	}
}

func TestStackName(t *testing.T) {
	t.Parallel()
	if got := run.StackName("platform-test", "dev"); got != "platform-test-dev" {
		t.Fatalf("StackName = %q", got)
	}
}

func TestCheckNoServerlessStackDerivesName(t *testing.T) {
	t.Parallel()
	cfn := fakes.NewCloudFormation()
	cfn.AddStack("platform-test-dev", types.StackStatusUpdateComplete)
	err := run.CheckNoServerlessStack(t.Context(), cfn, "platform-test", "dev")
	var se *run.StackExistsError
	if !errors.As(err, &se) || se.Name != "platform-test-dev" {
		t.Fatalf("err = %v", err)
	}
	if err := run.CheckNoServerlessStack(t.Context(), cfn, "platform-test", "prod"); err != nil {
		t.Fatalf("prod has no stack: %v", err)
	}
	if err := run.CheckNoServerlessStack(t.Context(), cfn, "", "dev"); !errors.Is(err, run.ErrStackUnverified) {
		t.Fatalf("empty service: %v", err)
	}
	if err := run.CheckNoServerlessStack(t.Context(), cfn, "platform-test", ""); !errors.Is(err, run.ErrStackUnverified) {
		t.Fatalf("empty stage: %v", err)
	}
}

// The real SDK returns OperationError -> ResponseError -> GenericAPIError, so
// the error code must be read with errors.As, not a type assertion.
func wrapOp(err error) error {
	return &smithy.OperationError{ServiceID: "CloudFormation", OperationName: "DescribeStacks", Err: err}
}

func TestOnboardPassesWhenStackMissingWrappedInOperationError(t *testing.T) {
	t.Parallel()
	cfn := &failingCFN{inner: fakes.NewCloudFormation(), err: wrapOp(apiErr("ValidationError", "Stack with id "+stack+" does not exist"))}
	if err := run.CheckNoStack(t.Context(), cfn, stack); err != nil {
		t.Fatalf("wrapped not-found must pass: %v", err)
	}
}

func TestOnboardFailsClosedWhenWrappedInOperationError(t *testing.T) {
	t.Parallel()
	cause := wrapOp(apiErr("AccessDenied", "nope"))
	cfn := &failingCFN{inner: fakes.NewCloudFormation(), err: cause}
	err := run.CheckNoStack(t.Context(), cfn, stack)
	if err == nil || errors.Is(err, run.ErrStackExists) || !errors.Is(err, run.ErrStackUnverified) || !errors.Is(err, cause) {
		t.Fatalf("err = %v", err)
	}
}
