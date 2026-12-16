package recover

import (
	"errors"
	"fmt"
	"strings"

	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// rollbackKit holds the steps of the rollback of ONE operation, wired with the
// lease Guard exactly as run's Kit is (X3's Guard, X5's Guard, X8's Guard). The
// steps are the same packages G1 uses: nothing here reimplements a restore.
//
// run.Kit cannot be used from this package (run imports recover, so recover
// importing run would be a cycle); the wiring below is the subset a rollback needs.
type rollbackKit struct {
	eng     *engine.Engine
	alias   *alias.Controller
	runtime *runtime.Steps
	life    *lifecycle.Steps
	api     *httpapisteps.Steps // nil when the deploy did not reconcile an HTTP API
	undo    *triggers.Undoer    // nil when no Triggers client was given
}

func (r *rollbacker) newKit() (*rollbackKit, error) {
	c := r.d.Clients
	if c.Invoker == nil || c.Metrics == nil {
		return nil, fmt.Errorf("%w: rollback needs the Lambda invoker and CloudWatch to validate a restored alias", ErrRollbackInput)
	}
	clk := r.d.clock()
	opID := r.state.ActiveOperationID
	eng, err := engine.New(r.work, engine.Config{
		PK: r.pk, OpID: opID, ExecutionID: execIDOf(r.in.Owner), Lease: r.lease, Steps: r.d.Store, Clock: clk,
	})
	if err != nil {
		return nil, err
	}
	k := &rollbackKit{eng: eng}
	if k.alias, err = alias.New(alias.Config{
		Engine: eng, Steps: r.d.Store, PK: r.pk, OpID: opID, Lambda: c.Lambda, Invoker: c.Invoker, Metrics: c.Metrics, Clock: clk,
	}); err != nil {
		return nil, err
	}
	k.runtime = &runtime.Steps{Lambda: c.Lambda, Clock: clk, Guard: eng.GuardCall}
	k.life = &lifecycle.Steps{
		Engine: eng, Ledger: r.d.Store, PK: r.pk, OpID: opID, Lambda: c.Lambda, Guard: r.lease.Guard,
		Aliases: c.Aliases, Triggers: c.Lifecycle, Clock: clk,
	}
	if c.Triggers != nil {
		if k.undo, err = triggers.NewUndoer(eng, c.Triggers, r.lease.Guard); err != nil {
			return nil, err
		}
	}
	if c.API != nil {
		if k.api, err = httpapisteps.New(httpapisteps.Config{
			Engine: eng, API: c.API, Permissions: c.APIPerms, Ledger: r.d.Store, PK: r.pk, OpID: opID, Guard: r.lease.Guard,
		}); err != nil {
			return nil, err
		}
	}
	return k, nil
}

// execIDOf is STEP.executionId: the per-process part of the owner name
// ("<run>/<attempt>/<execID>").
func execIDOf(o store.Owner) string {
	if rest, ok := strings.CutPrefix(o.Name, o.RunID+"/"); ok {
		return rest
	}
	return o.Name
}

// BlockReasonOfWriteFailure maps a DynamoDB write that ran out of retries (engine.ErrWriteRetriesExhausted) to its block
// reason; ok is false for any other error. It is the ONE place of the rule, used by run.blockReasonOf and by rollback.
// The close of a step (engine.WriteError with Intent false) comes after the Lambda call, so its result is unknown
// (AWS_RESULT_UNKNOWN); every other write (the INTENT, which comes before the call, the reservation, the rows, the close of the
// operation) leaves no Lambda call pending: AWS_ERROR.
func BlockReasonOfWriteFailure(err error) (model.BlockReason, bool) {
	if !errors.Is(err, engine.ErrWriteRetriesExhausted) {
		return "", false
	}
	if we := (*engine.WriteError)(nil); errors.As(err, &we) && !we.Intent {
		return model.BlockAWSResultUnknown, true
	}
	return model.BlockAWSError, true
}

// rollbackBlockReason maps what failed to the closed code of OP.blockReason, with
// the same rule as run's blockReasonOf (the specific cases first).
func rollbackBlockReason(err error) model.BlockReason {
	var quota *lambdatypes.CodeStorageExceededException
	switch {
	case err == nil:
		return model.BlockManualIntervention
	case errors.Is(err, store.ErrLeaseLost), errors.Is(err, store.ErrLeaseExpired), errors.Is(err, store.ErrLeaseTooShort), errors.Is(err, ErrRollbackLease):
		return model.BlockLeaseLost
	case errors.Is(err, engine.ErrResultUnknown), errors.Is(err, engine.ErrIndeterminate):
		return model.BlockAWSResultUnknown
	case errors.Is(err, engine.ErrWriteRetriesExhausted):
		r, _ := BlockReasonOfWriteFailure(err)
		return r
	case errors.Is(err, alias.ErrAliasDrift), errors.Is(err, lambdasteps.ErrLatestMismatch):
		return model.BlockDrift
	case errors.As(err, &quota):
		return model.BlockCodeStorageQuota
	case errors.Is(err, errManual), errors.Is(err, ErrRollbackPending):
		return model.BlockManualIntervention
	case errors.Is(err, baseline.ErrIntegrity):
		return model.BlockCheckFailed
	case isRollbackCheck(err):
		return model.BlockCheckFailed
	}
	return model.BlockAWSError
}

// errManual marks a failure that only a person can decide (an alias someone moved,
// a baseline that was not recorded, a mapping that delivers to $LATEST).
var errManual = errors.New("recover: a person has to decide")

func isRollbackCheck(err error) bool {
	for _, target := range []error{
		alias.ErrValidation, alias.ErrHealthcheck, alias.ErrBaselineUnavailable, alias.ErrHealthcheckRequired, alias.ErrSplitTraffic,
		alias.ErrNotCleared, alias.ErrVersionMismatch, alias.ErrInvalidMove,
		lifecycle.ErrValidationPending, lifecycle.ErrLedgerNotClean, lifecycle.ErrDeleteProtected, lifecycle.ErrCreateFailed, lifecycle.ErrNotCreatedByOperation,
		httpapisteps.ErrNoPreviousDeployment,
		engine.ErrPreviousNotConfirmed, engine.ErrNotApplied,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	var h *alias.HealthcheckError
	var v *alias.ValidationError
	return errors.As(err, &h) || errors.As(err, &v)
}
