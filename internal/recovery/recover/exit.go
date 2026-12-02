package recover

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// ErrExitRefused: `exit` stopped before writing anything. The message says why.
var ErrExitRefused = errors.New("exit refused")

// ExitOptions are the flags of `exit`.
type ExitOptions struct {
	Service, Stage, Account, Region string
	// StackName is the CloudFormation stack that owns the service again (default <service>-<stage>).
	StackName string
	// Actor signs the EXIT operation (a hash or a role, never a name).
	Actor telemetry.Actor
}

// exitStable are the stack states in which Serverless really owns the service again.
var exitStable = map[cfntypes.StackStatus]bool{
	cfntypes.StackStatusCreateComplete: true, cfntypes.StackStatusUpdateComplete: true, cfntypes.StackStatusImportComplete: true,
}

// maxExitTries bounds the re-send of the exit transaction after an unknown result (the own-write check makes it safe).
const maxExitTries = 3

// RunExit runs `exit` (DEV-964): the service went back to Serverless, so its ledger is marked as exited. It
// writes one EXIT operation and the markers in STATE in one transaction; it deletes nothing and moves neither
// the generation nor the baseline. Conditions, all checked before the write: the service is registered,
// AVAILABLE with no operation and not exited, and the stack exists in a stable state (a stack that cannot be
// read refuses: fail closed).
func RunExit(ctx context.Context, env CommandEnv, opts ExitOptions) error {
	st, _, err := env.open(ctx)
	if err != nil {
		return err
	}
	if env.CFN == nil {
		return errors.New("exit needs a CloudFormation client, which is not wired in this build")
	}
	account, region, err := env.identity(ctx, opts.Account, opts.Region)
	if err != nil {
		return err
	}
	pk := model.PartitionKey(account, region, opts.Service, opts.Stage)
	state, err := st.GetStateRaw(ctx, pk)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: %s/%s is not registered in draft-deploy", ErrExitRefused, opts.Service, opts.Stage)
	case err != nil:
		return fmt.Errorf("exit: read STATE: %w", err)
	case state.Exited:
		return fmt.Errorf("%w: %s/%s already left draft-deploy (operation %s)", ErrExitRefused, opts.Service, opts.Stage, state.ExitOpID)
	case state.Availability != model.AvailabilityAvailable || state.ActiveOperationID != "":
		return fmt.Errorf("%w: %s/%s is %s (operation %q open): finish or cancel it first", ErrExitRefused, opts.Service, opts.Stage, state.Availability, state.ActiveOperationID)
	}
	stackName := statusOr(opts.StackName, opts.Service+"-"+opts.Stage)
	stackID, err := stableStack(ctx, env.CFN, stackName)
	if err != nil {
		return err
	}
	cur, err := st.GetStateRaw(ctx, pk) // nothing moved while the stack was read
	if err != nil || cur.Generation != state.Generation || cur.LeaseEpoch != state.LeaseEpoch {
		return fmt.Errorf("%w: the state of %s/%s changed while exit was checking it, run it again (%v)", ErrExitRefused, opts.Service, opts.Stage, err)
	}
	in := store.ExitInput{State: state, OpID: "op-exit-" + env.newID(), Actor: statusOr(opts.Actor.String(), "operator"), StackID: stackID}
	for try := 1; ; try++ {
		_, err = st.Exit(ctx, in)
		if !errors.Is(err, store.ErrResultUnknown) || try >= maxExitTries {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("exit: write the exit of %s/%s: %w", opts.Service, opts.Stage, err)
	}
	_, err = fmt.Fprintf(env.Out, "%s/%s left draft-deploy at generation %d (operation %s, stack %s). Onboard it again with `deploy --reonboard` to bring it back.\n",
		opts.Service, opts.Stage, state.Generation, in.OpID, stackID)
	return err
}

// stableStack returns the id of the stack when it exists in a stable state.
func stableStack(ctx context.Context, cfn awsapi.CloudFormation, name string) (string, error) {
	out, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: &name})
	if err != nil {
		var ae smithy.APIError
		if errors.As(err, &ae) && ae.ErrorCode() == "ValidationError" && strings.TrimSpace(ae.ErrorMessage()) == "Stack with id "+name+" does not exist" {
			return "", fmt.Errorf("%w: the stack %s does not exist: Serverless does not own the service", ErrExitRefused, name)
		}
		return "", fmt.Errorf("%w: the stack %s could not be read: %w", ErrExitRefused, name, err)
	}
	if out == nil || len(out.Stacks) != 1 || out.Stacks[0].StackId == nil || out.Stacks[0].StackName == nil || *out.Stacks[0].StackName != name {
		return "", fmt.Errorf("%w: describing the stack %s did not return exactly that stack", ErrExitRefused, name)
	}
	s := out.Stacks[0]
	if !exitStable[s.StackStatus] {
		return "", fmt.Errorf("%w: the stack %s is %s, not CREATE_COMPLETE, UPDATE_COMPLETE or IMPORT_COMPLETE", ErrExitRefused, name, s.StackStatus)
	}
	return *s.StackId, nil
}
