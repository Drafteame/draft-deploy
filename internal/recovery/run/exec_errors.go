package run

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/iam"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// ErrUnsupportedPlan: the plan cannot be executed safely as it is. Nothing was
// changed in AWS.
var ErrUnsupportedPlan = errors.New("run: plan not supported")

// UnsupportedPlanError says why.
type UnsupportedPlanError struct{ Reason string }

func (e *UnsupportedPlanError) Error() string {
	return fmt.Sprintf("%v: %s", ErrUnsupportedPlan, e.Reason)
}

// Is makes errors.Is(err, ErrUnsupportedPlan) true.
func (e *UnsupportedPlanError) Is(t error) bool { return t == ErrUnsupportedPlan }

// blockReasonOf maps what failed to the closed code of OP.blockReason (R1:
// recover.Describe says what each one tells the operator). The rule, in this
// order (the specific cases first):
//
//   - the lease could not be kept: LEASE_LOST;
//   - a step may or may not have been applied (UNKNOWN, INTENT): AWS_RESULT_UNKNOWN. That includes the
//     close of a step (CONFIRMED, FAILED, UNKNOWN) that DynamoDB would not take after the Lambda call was
//     made, whatever the form of the failure (timeout, 5xx or throttling): engine.WriteError, not the INTENT;
//   - a DynamoDB write that kept failing with a transient error (engine.ErrWriteRetriesExhausted) when NO
//     Lambda call is pending: the write of the INTENT of a step (it comes before the call), the reservation,
//     the FUNCTION rows, the alias baselines, the OP phase, the close of the operation. Nothing is unknown in
//     AWS, the ledger or the state could not be written: AWS_ERROR (the closed catalog has no store reason;
//     "AWS rejected a call, or the retries ran out"), whatever the form of the failure;
//   - AWS is not what the deploy expected in the middle of it (the alias or $LATEST
//     moved): DRIFT;
//   - a rule of the product refuses the change (IAM removal, a role that is not
//     ours, a plan that cannot be validated): UNSUPPORTED_CHANGE;
//   - the code storage quota of the account: CODE_STORAGE_QUOTA;
//   - a validation or a gate said no (healthcheck, error rate, X5/X8 gates, a
//     baseline that cannot be compared): CHECK_FAILED;
//   - everything else AWS answered (throttling that ran out, permissions, a
//     provisioned concurrency that failed): AWS_ERROR.
func blockReasonOf(err error) model.BlockReason {
	var quota *lambdatypes.CodeStorageExceededException
	switch {
	case err == nil:
		return model.BlockManualIntervention
	case errors.Is(err, store.ErrLeaseLost), errors.Is(err, store.ErrLeaseExpired), errors.Is(err, store.ErrLeaseTooShort), errors.Is(err, ErrRenewalFailed):
		return model.BlockLeaseLost
	case errors.Is(err, engine.ErrResultUnknown):
		return model.BlockAWSResultUnknown
	case errors.Is(err, engine.ErrWriteRetriesExhausted):
		r, _ := recover.BlockReasonOfWriteFailure(err) // the one rule, shared with rollback
		return r
	case errors.Is(err, alias.ErrAliasDrift), errors.Is(err, lambdasteps.ErrLatestMismatch):
		return model.BlockDrift
	case errors.Is(err, iam.ErrRemovalRejected), errors.Is(err, iam.ErrRoleNotManaged), errors.Is(err, ErrUnsupportedPlan):
		return model.BlockUnsupportedChange
	case errors.As(err, &quota), strings.Contains(err.Error(), "CodeStorageExceeded"):
		return model.BlockCodeStorageQuota
	case errors.Is(err, engine.ErrNotApplied) && telemetry.ClassifyError(err) == telemetry.ClassThrottle:
		return model.BlockAWSError // a throttle that ran out its retries, read back as "not complete": AWS refused, nothing wrong with a check
	case isCheck(err):
		return model.BlockCheckFailed
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return model.BlockManualIntervention // stopped from outside, with nothing pending to resolve
	}
	if telemetry.ClassifyError(err) == telemetry.ClassLostResponse {
		return model.BlockAWSResultUnknown
	}
	return model.BlockAWSError
}

// isCheck lists the errors that mean "a check refused", not "AWS failed".
func isCheck(err error) bool {
	for _, target := range []error{
		alias.ErrValidation, alias.ErrHealthcheck, alias.ErrBaselineUnavailable, alias.ErrHealthcheckRequired, alias.ErrSplitTraffic,
		alias.ErrNotCleared, alias.ErrVersionMismatch, alias.ErrInvalidMove,
		lambdasteps.ErrPublishedMismatch, lambdasteps.ErrUpdateFailed, lambdasteps.ErrRevisionRequired,
		lifecycle.ErrValidationPending, lifecycle.ErrLedgerNotClean, lifecycle.ErrDeleteProtected, lifecycle.ErrCreateFailed,
		triggers.ErrValidationPending, triggers.ErrLedgerNotClean,
		ErrIncompleteSnapshot, ErrAliasMismatch, ErrInvalidPlanOrder, ErrInvalidInput,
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

// failedStep is the number of the ledger step that blocks the operation: the one
// the engine names in its error, or else the last step that is not CONFIRMED. 0
// when the operation failed before any step.
func (x *executor) failedStep(err error) int64 {
	var sf *engine.StepFailedError
	var un *engine.UnknownError
	var pc *engine.PreviousNotConfirmedError
	switch {
	case errors.As(err, &sf):
		return sf.Seq
	case errors.As(err, &un):
		return un.Seq
	case errors.As(err, &pc):
		return pc.Seq
	}
	if open := x.kit.Engine.Open(); len(open) > 0 {
		return lowestSeq(open) // several lanes may be open: the lowest is the one that blocks
	}
	if last, ok := x.kit.Engine.Last(); ok && last.Status != model.StepConfirmed {
		return stepSeq(last)
	}
	return 0
}

// stepSeq reads the sequence number from a STEP row key (OP#<id>#STEP#<%012d>).
func stepSeq(s model.Step) int64 {
	i := strings.LastIndex(s.SK, "#STEP#")
	if i < 0 {
		return 0
	}
	n, err := strconv.ParseInt(s.SK[i+len("#STEP#"):], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// lowestSeq is the lowest ledger step number of rows (0 when there are none).
func lowestSeq(rows []model.Step) int64 {
	var low int64
	for _, r := range rows {
		if n := stepSeq(r); low == 0 || (n > 0 && n < low) {
			low = n
		}
	}
	return low
}
