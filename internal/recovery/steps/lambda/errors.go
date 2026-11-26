package lambda

import (
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of the step family; distinguish them with errors.Is.
var (
	// ErrInvalidParams: the step was built with bad input. Nothing was written
	// and AWS was not called (no step exists).
	ErrInvalidParams = errors.New("lambda steps: invalid input")
	// ErrVersionIDRequired: a code step without the S3 object version. Without
	// it Lambda would read whatever the key holds when it reads, not the bytes
	// P2 verified (TOCTOU between verify and Lambda's read).
	ErrVersionIDRequired = fmt.Errorf("%w: the S3 object version of the verified ZIP is required", ErrInvalidParams)
	// ErrUpdateFailed: Lambda accepted the update and then reported
	// LastUpdateStatus=Failed. The change did not take effect.
	ErrUpdateFailed = errors.New("lambda steps: the function update failed")
	// ErrLatestMismatch: $LATEST is not what the package asks for, so it must
	// not be published.
	ErrLatestMismatch = errors.New("lambda steps: $LATEST differs from the desired code or configuration")
	// ErrPublishedMismatch: the published version does not have the desired
	// code or configuration, so the alias must not move to it.
	ErrPublishedMismatch = errors.New("lambda steps: the published version differs from the desired code or configuration")
)

// mismatchError says which fields differ. It never carries values.
type mismatchError struct {
	kind   error
	fields []string
}

func (e *mismatchError) Error() string { return fmt.Sprintf("%v: %v", e.kind, e.fields) }
func (e *mismatchError) Unwrap() error { return e.kind }

// unknownAfterCall marks a failure that happened after a mutating call was
// accepted (a failed read, a wait that ran out): AWS may have applied the change,
// so the engine must leave the step UNKNOWN and verify, never close it FAILED.
func unknownAfterCall(what string, err error) error {
	return fmt.Errorf("%w: %s: %w", engine.ErrResultUnknown, what, err)
}

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrInvalidParams), errors.Is(err, ErrUpdateFailed), errors.Is(err, ErrLatestMismatch), errors.Is(err, ErrPublishedMismatch):
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}

// ErrBusy: the function still has an update in progress, so a new update would
// be refused. Nothing was applied; the engine waits and calls again.
var ErrBusy = errors.New("lambda steps: the function has an update in progress")

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrBusy) {
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}
