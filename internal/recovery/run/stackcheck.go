package run

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// runbookDoc is where the refusal messages send the operator.
const runbookDoc = "docs/recovery/runbook-serverless-onboarding.md"

var (
	// ErrStackExists is matched with errors.Is when the Serverless CloudFormation
	// stack of the service still exists, in any state except DELETE_COMPLETE.
	ErrStackExists = errors.New("serverless cloudformation stack still exists")

	// ErrStackUnverified is matched with errors.Is when the check could not
	// establish whether the stack exists (AWS error, throttling, canceled
	// context, empty name, unexpected response). It never matches ErrStackExists.
	ErrStackUnverified = errors.New("cannot verify that the serverless cloudformation stack is gone")
)

// StackExistsError says which stack blocks the onboarding and in which state.
// errors.Is(err, ErrStackExists) is true for it.
type StackExistsError struct {
	Name   string
	Status string
}

// Error implements error.
func (e *StackExistsError) Error() string {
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
func CheckNoServerlessStack(ctx context.Context, cfn awsapi.CloudFormation, service, stage string) error {
	if strings.TrimSpace(service) == "" || strings.TrimSpace(stage) == "" {
		return fmt.Errorf("%w: service %q and stage %q must both be set", ErrStackUnverified, service, stage)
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
		return fmt.Errorf("%w: empty stack name", ErrStackUnverified)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %q: %w", ErrStackUnverified, stackName, err)
	}
	name := stackName
	out, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: &name})
	if err != nil {
		if isStackNotFound(err) {
			return nil
		}
		return fmt.Errorf("%w: describe stack %q: %w", ErrStackUnverified, stackName, err)
	}
	if out == nil || len(out.Stacks) != 1 {
		n := 0
		if out != nil {
			n = len(out.Stacks)
		}
		return fmt.Errorf("%w: describe stack %q returned %d stacks, want 1", ErrStackUnverified, stackName, n)
	}
	st := out.Stacks[0]
	if !matchesStack(st, stackName) {
		return fmt.Errorf("%w: describe stack %q returned a different stack", ErrStackUnverified, stackName)
	}
	switch st.StackStatus {
	case "":
		return fmt.Errorf("%w: stack %q came back without a status", ErrStackUnverified, stackName)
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
// code ValidationError with a "does not exist" message. Other ValidationErrors
// (bad name, etc.) are not proof that the stack is gone.
func isStackNotFound(err error) bool {
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		return false
	}
	return ae.ErrorCode() == "ValidationError" && strings.Contains(ae.ErrorMessage(), "does not exist")
}
