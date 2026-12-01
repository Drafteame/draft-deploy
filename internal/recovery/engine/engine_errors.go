package engine

import (
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of the engine; distinguish them with errors.Is / errors.As.
var (
	// ErrPreviousNotConfirmed: the previous step is not CONFIRMED (SPEC: a step
	// never starts without the previous one CONFIRMED). Nothing was written and
	// AWS was not called.
	ErrPreviousNotConfirmed = errors.New("engine: the previous step is not CONFIRMED")
	// ErrResultUnknown: the step may or may not have been applied by AWS. It is
	// left UNKNOWN (or INTENT) for verify/resume to resolve. Telemetry class:
	// lost_response.
	ErrResultUnknown = errors.New("engine: step result unknown")
	// ErrNotApplied: verify read AWS and the change is not there; the step was
	// closed FAILED. A retry is a new step (Spec.AfterFailed).
	ErrNotApplied = errors.New("engine: AWS does not have the change")
	// ErrNothingToResolve: Resolve found no step in INTENT or UNKNOWN.
	ErrNothingToResolve = errors.New("engine: no step to resolve")
	// ErrStopped: the cooperative stop of the run is set (Config.Stopper). Run returns it before writing the
	// INTENT: no row exists and AWS was not called. It is not a failure of the step.
	ErrStopped = errors.New("engine: the run was stopped")
	// ErrInvalidSpec: the Spec or Config is malformed.
	ErrInvalidSpec = errors.New("engine: invalid input")
)

// PreviousNotConfirmedError carries the step that blocks the next one.
type PreviousNotConfirmedError struct {
	Seq    int64
	Status model.StepStatus
}

func (e *PreviousNotConfirmedError) Error() string {
	return fmt.Sprintf("%v: step %d is %s", ErrPreviousNotConfirmed, e.Seq, e.Status)
}
func (e *PreviousNotConfirmedError) Unwrap() error { return ErrPreviousNotConfirmed }

// UnknownError: step Seq may or may not have been applied.
type UnknownError struct {
	Seq int64
	Err error // what AWS (or verify) answered; may be nil
}

func (e *UnknownError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("%v: step %d", ErrResultUnknown, e.Seq)
	}
	return fmt.Sprintf("%v: step %d: %v", ErrResultUnknown, e.Seq, e.Err)
}
func (e *UnknownError) Unwrap() []error {
	if e.Err == nil {
		return []error{ErrResultUnknown}
	}
	return []error{ErrResultUnknown, e.Err}
}

// StepFailedError: step Seq was closed FAILED. Err is what AWS answered, or
// ErrNotApplied when verify found nothing.
type StepFailedError struct {
	Seq int64
	Err error
}

func (e *StepFailedError) Error() string {
	return fmt.Sprintf("engine: step %d FAILED: %v", e.Seq, e.Err)
}
func (e *StepFailedError) Unwrap() error { return e.Err }

// WriteError: a DynamoDB write of the ledger for step Seq failed (after the retries, when it was transient).
// Intent says which write: true for the INTENT, which is written BEFORE the AWS call, so no AWS call was made
// for the step; false for the write that closes it (CONFIRMED, FAILED or UNKNOWN), which comes after the call, so
// AWS may have applied it. The block reason depends on it (run.blockReasonOf). Unwrap gives the write error.
type WriteError struct {
	Seq    int64
	Intent bool
	Err    error
}

func (e *WriteError) Error() string {
	what := "close"
	if e.Intent {
		what = "INTENT"
	}
	return fmt.Sprintf("engine: step %d: %s write: %v", e.Seq, what, e.Err)
}
func (e *WriteError) Unwrap() error { return e.Err }

// guardError marks a refusal of the lease guard, which is neither a step result
// nor retryable: AWS was not called and the step stays as it was.
type guardError struct{ err error }

func (e *guardError) Error() string { return e.err.Error() }
func (e *guardError) Unwrap() error { return e.err }

func init() {
	// A step left UNKNOWN is a lost response whatever the transport said
	// (timeout, 5xx, a cut connection): that is the class dashboards group by.
	telemetry.RegisterLostResponse(ErrResultUnknown)
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrPreviousNotConfirmed) || errors.Is(err, ErrInvalidSpec) || errors.Is(err, ErrNothingToResolve) {
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}
