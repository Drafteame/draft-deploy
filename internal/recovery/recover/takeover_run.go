package recover

import (
	"context"
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// RunTakeover is Takeover inside the recovery.run span of the command
// (deploy.command=takeover; CONTRACTS, span tree: every command that acts on an
// operation opens it). info carries service and stage; the op, its kind and
// direction and the new lease epoch are added as the run learns them.
//
// The run links to the first run of the operation (Op.TraceParent). That needs
// the op, so the active op is read once before the span starts; if that read
// fails the run simply starts without the link and Takeover reports the real
// error. A refusal because the previous run is alive (or the lease is not
// expired, or GitHub did not answer) ends the run as busy, any other error as
// failed; a success sets no outcome because the operation stays BLOCKED until
// resume or rollback decides.
func RunTakeover(ctx context.Context, st TakeoverStore, gh awsapi.GitHub, in TakeoverInput, info telemetry.RunInfo) (res TakeoverResult, err error) {
	var previous string
	if state, e := st.GetState(ctx, in.PK); e == nil && state.ActiveOperationID != "" {
		if op, e := st.GetOp(ctx, in.PK, state.ActiveOperationID); e == nil {
			previous = op.TraceParent
			info.OpID, info.OpKind, info.Direction = state.ActiveOperationID, op.Kind, op.Direction
		}
	}
	info.Command = telemetry.CommandTakeover
	ctx, end := telemetry.StartRun(ctx, info, previous)
	defer telemetry.EndWith(end, &err)()
	res, err = Takeover(ctx, st, gh, in)
	switch {
	case err == nil:
		telemetry.UpdateRun(ctx, telemetry.RunInfo{OpID: res.OpID, LeaseEpoch: leaseEpoch(res)})
	case errors.Is(err, ErrRunStillActive), errors.Is(err, ErrLeaseNotExpired), errors.Is(err, ErrCannotConfirm):
		telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeBusy})
	default:
		telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeFailed})
	}
	return res, err
}

func leaseEpoch(r TakeoverResult) int64 {
	if r.Lease == nil {
		return 0
	}
	return r.Lease.Epoch
}
