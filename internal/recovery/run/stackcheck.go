package run

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// runbookDoc is where the refusal messages send the operator.
const runbookDoc = "docs/recovery/runbook-serverless-onboarding.md"

// cfnStackTag is the tag CloudFormation adds to every Lambda function it
// creates, whatever the stack is called.
const cfnStackTag = "aws:cloudformation:stack-name"

// cfnStackIDTag is the companion tag with the stack ARN
// (arn:aws:cloudformation:<region>:<account>:stack/<name>/<uuid>).
const cfnStackIDTag = "aws:cloudformation:stack-id"

var (
	// ErrStackExists is matched with errors.Is when the Serverless CloudFormation
	// stack of the service still exists, in any state except DELETE_COMPLETE.
	ErrStackExists = errors.New("serverless cloudformation stack still exists")

	// ErrStackUnverified is matched with errors.Is when the check could not
	// establish whether the stack exists (AWS error, throttling, canceled
	// context, empty name, unexpected response). It never matches ErrStackExists.
	ErrStackUnverified = errors.New("cannot verify that the serverless cloudformation stack is gone")
)

// errBadInput marks an unverifiable outcome that comes from invalid input or an
// unexpected AWS answer (not from AWS failing). It only drives the telemetry
// class (validation); callers match ErrStackUnverified.
var errBadInput = errors.New("invalid input or unexpected response")

func init() {
	// The stack checks are classified for the trace (the error.class that S6's
	// recovery.onboard span gets through telemetry.SetError). An unverifiable
	// outcome caused by AWS keeps the class of its cause (permission, throttle,
	// timeout, canceled...), which the built-in rules give.
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrStackExists):
			return telemetry.ClassConflict, true
		case errors.Is(err, errBadInput):
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}

// StackExistsError says which stack blocks the onboarding and in which state.
// errors.Is(err, ErrStackExists) is true for it.
//
// When it comes from CheckFunctionsNotManagedByStack, Function names the Lambda
// that carries the CloudFormation tag and Status is empty.
type StackExistsError struct {
	Name     string
	Status   string
	Function string
}

// Error implements error.
func (e *StackExistsError) Error() string {
	if e.Function != "" {
		return fmt.Sprintf("%v: function %q is managed by stack %q, in state %s (tag %s); retain its resources and delete the stack first, see %s",
			ErrStackExists, e.Function, e.Name, e.Status, cfnStackTag, runbookDoc)
	}
	return fmt.Sprintf("%v: stack %q is in state %s; retain its resources and delete it first, see %s",
		ErrStackExists, e.Name, e.Status, runbookDoc)
}

// Is makes errors.Is(err, ErrStackExists) true.
func (e *StackExistsError) Is(target error) bool { return target == ErrStackExists }

// StackName returns the name Serverless gives the CloudFormation stack of a
// service: "<service>-<stage>" (the Serverless default; this repo's services do
// not override it). Callers whose service sets a custom stack name must pass it
// to CheckNoStack directly.
func StackName(service, stage string) string { return service + "-" + stage }

// CheckNoServerlessStack is CheckNoStack for the stack named by StackName.
//
// It is only a FALLBACK: a service with a custom provider.stackName has a stack
// that this derived name does not point at, and the check would pass with the
// real stack alive (fails open). S6/G1 must receive the explicit stackName from
// the service config and call CheckNoStack with it, and must ALWAYS also call
// CheckFunctionsNotManagedByStack, which does not depend on the name.
func CheckNoServerlessStack(ctx context.Context, cfn awsapi.CloudFormation, service, stage string) error {
	if strings.TrimSpace(service) == "" || strings.TrimSpace(stage) == "" {
		return fmt.Errorf("%w: %w: service %q and stage %q must both be set", ErrStackUnverified, errBadInput, service, stage)
	}
	return CheckNoStack(ctx, cfn, StackName(service, stage))
}

// CheckNoStack refuses the onboarding (first deploy) of a service whose
// CloudFormation stack still exists. S6 (onboarding) calls it first: before
// creating the STATE row, and before touching any Lambda alias or version. G1
// reaches it only through S6.
//
// It returns nil only when it is certain the stack does not exist: AWS answers
// ValidationError "Stack with id X does not exist", or the stack is
// DELETE_COMPLETE. If the stack exists in any other state, including
// *_IN_PROGRESS, *_FAILED, DELETE_IN_PROGRESS and DELETE_FAILED, it returns a
// *StackExistsError (errors.Is ErrStackExists).
//
// Any other outcome fails closed with an error that wraps ErrStackUnverified and
// is not ErrStackExists: AccessDenied, throttling, 5xx, canceled context, an
// empty name, an empty or unexpected response. If it cannot be said that the
// stack is gone, onboarding must not go on: a migrated service with a live stack
// is dangerous (deleting or updating the stack breaks the service, and running
// Serverless over it overwrites what draft-deploy deployed).
//
// It only calls DescribeStacks (read only).
func CheckNoStack(ctx context.Context, cfn awsapi.CloudFormation, stackName string) error {
	if strings.TrimSpace(stackName) == "" {
		// An empty StackName would make DescribeStacks list every stack.
		return fmt.Errorf("%w: %w: empty stack name", ErrStackUnverified, errBadInput)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %q: %w", ErrStackUnverified, stackName, err)
	}
	name := stackName
	out, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: &name})
	if err != nil {
		if isStackNotFound(err, stackName) {
			return nil
		}
		return fmt.Errorf("%w: describe stack %q: %w", ErrStackUnverified, stackName, err)
	}
	if out == nil || len(out.Stacks) != 1 {
		n := 0
		if out != nil {
			n = len(out.Stacks)
		}
		return fmt.Errorf("%w: %w: describe stack %q returned %d stacks, want 1", ErrStackUnverified, errBadInput, stackName, n)
	}
	st := out.Stacks[0]
	if !matchesStack(st, stackName) {
		return fmt.Errorf("%w: %w: describe stack %q returned a different stack", ErrStackUnverified, errBadInput, stackName)
	}
	switch st.StackStatus {
	case "":
		return fmt.Errorf("%w: %w: stack %q came back without a status", ErrStackUnverified, errBadInput, stackName)
	case types.StackStatusDeleteComplete:
		return nil
	default:
		return &StackExistsError{Name: stackName, Status: string(st.StackStatus)}
	}
}

func matchesStack(st types.Stack, name string) bool {
	return (st.StackName != nil && *st.StackName == name) || (st.StackId != nil && *st.StackId == name)
}

// isStackNotFound recognizes CloudFormation's "stack does not exist" answer:
// code ValidationError and the exact message "Stack with id <name> does not
// exist" for the name that was asked. Any other ValidationError (bad name, or a
// message about something else) is not proof that the stack is gone.
func isStackNotFound(err error, name string) bool {
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		return false
	}
	return ae.ErrorCode() == "ValidationError" &&
		strings.TrimSpace(ae.ErrorMessage()) == "Stack with id "+name+" does not exist"
}

// CheckFunctionsNotManagedByStack is a second, name-independent safety net for
// the onboarding. CloudFormation tags every Lambda it creates with
// aws:cloudformation:stack-name, so a function that carries it names the stack
// that owns it, whatever that stack is called (CheckNoStack cannot see a stack
// with a custom provider.stackName if it is given the derived name).
//
// The tag only counts if the stack it NAMES still exists. Lambdas retained by a
// correct migration keep the tag after the stack is deleted; that leftover is
// harmless and must not refuse the onboarding. So for each existing function with
// the tag, the stack named by the tag is resolved with the same strict check as
// CheckNoStack (once per distinct stack name in the call):
//
//   - the stack exists (any state but DELETE_COMPLETE): *StackExistsError with the
//     function and the stack from the tag (errors.Is ErrStackExists);
//   - the stack does not exist (exact "Stack with id <name> does not exist", or
//     DELETE_COMPLETE): the function does not count;
//   - anything else, including AccessDenied, throttling, another ValidationError,
//     an unexpected response, or an empty or unreadable tag: ErrStackUnverified
//     wrapping the cause (fail closed, never "pass").
//
// A function that does not exist is skipped. An empty list or a blank name is an
// input error (ErrStackUnverified): with nothing to look at nothing was verified.
//
// S6/G1 must ALWAYS call both defenses, before creating the STATE row and before
// touching aliases or versions: CheckNoStack with the explicit stackName from the
// service config (CheckNoServerlessStack only as a fallback when there is none),
// and this one with the real function names of the service in that stage. It is
// read only. Required IAM permissions: lambda:GetFunction, lambda:ListTags and
// cloudformation:DescribeStacks. Without lambda:ListTags the tags would be
// invisible, so the check fails closed (ErrStackUnverified) instead of passing.
//
// Besides aws:cloudformation:stack-name it reads aws:cloudformation:stack-id (an
// ARN): alone it is resolved as is; with both, the name in the ARN must match the
// name tag or the check fails closed.
func CheckFunctionsNotManagedByStack(ctx context.Context, lam awsapi.LambdaReader, cfn awsapi.CloudFormation, functionNames []string) error {
	if len(functionNames) == 0 {
		return fmt.Errorf("%w: %w: no function names to check", ErrStackUnverified, errBadInput)
	}
	for _, fn := range functionNames {
		if strings.TrimSpace(fn) == "" {
			return fmt.Errorf("%w: %w: empty function name", ErrStackUnverified, errBadInput)
		}
	}
	resolved := map[string]error{} // stack name from a tag -> CheckNoStack result
	for _, fn := range functionNames {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: function %q: %w", ErrStackUnverified, fn, err)
		}
		name := fn
		out, err := lam.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: &name})
		if err != nil {
			var nf *lambdatypes.ResourceNotFoundException
			if errors.As(err, &nf) {
				continue
			}
			return fmt.Errorf("%w: get function %q: %w", ErrStackUnverified, fn, err)
		}
		if out == nil {
			return fmt.Errorf("%w: %w: get function %q returned nothing", ErrStackUnverified, errBadInput, fn)
		}
		if out.Configuration == nil || aws.ToString(out.Configuration.FunctionArn) == "" {
			return fmt.Errorf("%w: %w: get function %q returned no ARN", ErrStackUnverified, errBadInput, fn)
		}
		// Tags are read with ListTags on purpose: GetFunction only returns them
		// when the role has lambda:ListTags, and a hidden tag would read as "no tag".
		arn := aws.ToString(out.Configuration.FunctionArn)
		tagsOut, err := lam.ListTags(ctx, &lambda.ListTagsInput{Resource: &arn})
		if err != nil {
			var nf *lambdatypes.ResourceNotFoundException
			if errors.As(err, &nf) {
				continue
			}
			return fmt.Errorf("%w: list tags of %q (needs lambda:ListTags): %w", ErrStackUnverified, fn, err)
		}
		if tagsOut == nil {
			return fmt.Errorf("%w: %w: list tags of %q returned nothing", ErrStackUnverified, errBadInput, fn)
		}
		stackName, err := stackFromTags(fn, tagsOut.Tags)
		if err != nil {
			return err
		}
		if stackName == "" {
			continue
		}
		res, seen := resolved[stackName]
		if !seen {
			res = CheckNoStack(ctx, cfn, stackName)
			resolved[stackName] = res
		}
		if res == nil {
			continue // the tag names a stack that is gone: a harmless leftover
		}
		var se *StackExistsError
		if errors.As(res, &se) {
			return &StackExistsError{Name: se.Name, Status: se.Status, Function: fn}
		}
		return fmt.Errorf("function %q points to stack %q: %w", fn, stackName, res)
	}
	return nil
}

// stackFromTags returns the stack identifier a function's tags point to, or ""
// when it has no CloudFormation tag. The name tag wins; the id tag alone is used
// as is (CheckNoStack accepts an id). With both, the name inside the stack ARN
// must agree with the name tag. Empty or contradicting tags are ErrStackUnverified.
func stackFromTags(fn string, tags map[string]string) (string, error) {
	name, hasName := tags[cfnStackTag]
	id, hasID := tags[cfnStackIDTag]
	if hasName && strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("%w: %w: function %q has an empty %s tag", ErrStackUnverified, errBadInput, fn, cfnStackTag)
	}
	if hasID && strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("%w: %w: function %q has an empty %s tag", ErrStackUnverified, errBadInput, fn, cfnStackIDTag)
	}
	switch {
	case hasName && hasID:
		got, ok := stackNameFromARN(id)
		if !ok || got != name {
			return "", fmt.Errorf("%w: %w: function %q has contradicting tags %s=%q and %s=%q",
				ErrStackUnverified, errBadInput, fn, cfnStackTag, name, cfnStackIDTag, id)
		}
		return name, nil
	case hasName:
		return name, nil
	case hasID:
		return id, nil
	}
	return "", nil
}

// stackNameFromARN extracts <name> from arn:...:stack/<name>/<uuid>.
func stackNameFromARN(arn string) (string, bool) {
	_, rest, ok := strings.Cut(arn, ":stack/")
	if !ok {
		return "", false
	}
	name, _, ok := strings.Cut(rest, "/")
	return name, ok && name != ""
}
