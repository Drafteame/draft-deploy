package recover

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Tools that can own a service in a stage (DEV-972).
const (
	ToolDraftDeploy = "draft-deploy"
	ToolServerless  = "serverless"
)

// ErrOwnerMismatch: the tool a deploy is about to use is not the one that owns the service.
var ErrOwnerMismatch = errors.New("owner check failed")

// ExitOwnerRefused is the exit code of `check-owner` when it refuses the deploy: the tool is not the owner.
// Every other failure (a ledger or stack that cannot be read, a usage error) exits 1.
const ExitOwnerRefused = 3

// RefusedError: the deploy's tool is not the owner of the service. It wraps ErrOwnerMismatch, so a
// refusal and a read error both match ErrOwnerMismatch, and only a refusal matches RefusedError.
type RefusedError struct{ msg string }

func (e *RefusedError) Error() string { return e.msg }

func (e *RefusedError) Unwrap() error { return ErrOwnerMismatch }

func refusedf(format string, args ...any) error {
	return &RefusedError{msg: fmt.Sprintf(ErrOwnerMismatch.Error()+": "+format, args...)}
}

// CheckOwnerOptions are the flags of `check-owner`.
type CheckOwnerOptions struct {
	Service, Stage, Account, Region string
	// StackName is the Serverless stack of the service (default <service>-<stage>).
	StackName string
	// Tool is the tool the stage's deploy.type resolves to: ToolDraftDeploy or ToolServerless.
	Tool string
	// Reonboard says the deploy is a `deploy --reonboard`, the only deploy an exited service accepts.
	Reonboard bool
}

// RunCheckOwner checks, before a deploy, that the tool it will use is the one that owns the service (DEV-972).
// It reads the STATE row (one GetItem) and, only when the row is missing, the stack (one DescribeStacks). It
// writes nothing and fails closed: a row or a stack that cannot be read is a failure.
//
//	Serverless, ledger active          -> fails: draft-deploy still owns the service.
//	Serverless, no row or exited       -> ok.
//	draft-deploy, ledger active        -> ok.
//	draft-deploy, exited               -> ok only with Reonboard.
//	draft-deploy, no row, stack exists -> fails: Serverless owns it, onboard it first.
//	draft-deploy, no row, no stack     -> ok: a new service, its first deploy is the onboarding.
func RunCheckOwner(ctx context.Context, env CommandEnv, opts CheckOwnerOptions) error {
	if opts.Tool != ToolDraftDeploy && opts.Tool != ToolServerless {
		return fmt.Errorf("%w: --tool must be %q or %q, got %q", ErrOwnerMismatch, ToolDraftDeploy, ToolServerless, opts.Tool)
	}
	st, _, err := env.open(ctx)
	if err != nil {
		return err
	}
	account, region, err := env.identity(ctx, opts.Account, opts.Region)
	if err != nil {
		return err
	}
	name := opts.Service + "/" + opts.Stage
	state, err := st.GetStateRaw(ctx, model.PartitionKey(account, region, opts.Service, opts.Stage))
	found := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: reading the ledger of %s: %w", ErrOwnerMismatch, name, err)
	}

	switch {
	case opts.Tool == ToolServerless && found && !state.Exited:
		return refusedf("%s deploys with Serverless but draft-deploy still owns it (ledger %s, generation %d). "+
			"Set deploy.type of this stage to draft-deploy, or finish the way back to Serverless and run `draft-deploy exit --service-name %s --stage %s` (docs/recovery/runbook-exit.md)",
			name, state.Availability, state.Generation, opts.Service, opts.Stage)
	case opts.Tool == ToolServerless:
		_, err = fmt.Fprintf(env.Out, "%s: Serverless owns it (no active ledger)\n", name)
		return err
	case found && state.Exited && !opts.Reonboard:
		return refusedf("%s left draft-deploy (operation %s) and draft-deploy deploys are refused. "+
			"Deploy it with Serverless (deploy.type serverless for this stage), or bring it back with `deploy --reonboard` after deleting the Serverless stack (docs/recovery/runbook-exit.md, 4.10)",
			name, state.ExitOpID)
	case found:
		_, err = fmt.Fprintf(env.Out, "%s: draft-deploy owns it (generation %d)\n", name, state.Generation)
		return err
	}

	// draft-deploy, no ledger row: only a service without a Serverless stack can start there.
	if env.CFN == nil {
		return errors.New("check-owner needs a CloudFormation client, which is not wired in this build")
	}
	stack := statusOr(opts.StackName, opts.Service+"-"+opts.Stage)
	exists, err := stackExists(ctx, env.CFN, stack)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %s has no ledger and the stack %s could not be read: %w", ErrOwnerMismatch, name, stack, err)
	case exists:
		return refusedf("%s has no draft-deploy ledger but the Serverless stack %s exists. "+
			"Migrate it first (docs/recovery/runbook-serverless-onboarding.md) or set deploy.type of this stage to serverless", name, stack)
	}
	_, err = fmt.Fprintf(env.Out, "%s: new service (no ledger, no stack): its first draft-deploy deploy is the onboarding\n", name)
	return err
}

// stackExists reports whether the CloudFormation stack exists. Any answer other than "it does not exist" is an error.
func stackExists(ctx context.Context, cfn awsapi.CloudFormation, name string) (bool, error) {
	out, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: &name})
	if err != nil {
		var ae smithy.APIError
		if errors.As(err, &ae) && ae.ErrorCode() == "ValidationError" && strings.TrimSpace(ae.ErrorMessage()) == "Stack with id "+name+" does not exist" {
			return false, nil
		}
		return false, err
	}
	if out == nil || len(out.Stacks) == 0 {
		return false, nil
	}
	return true, nil
}
