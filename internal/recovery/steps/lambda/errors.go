package lambda

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/smithy-go"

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
	// ErrEnvironmentUnreadable: Lambda could not decrypt the environment of the
	// function (a KMS error), so it cannot be compared. It is reported as such
	// instead of as a mismatch that would never go away.
	ErrEnvironmentUnreadable = errors.New("lambda steps: the function environment cannot be read")
	// ErrSeqMismatch: the engine ran the step under a different number than the
	// one written in the description of the version. Contract error.
	ErrSeqMismatch = errors.New("lambda steps: the engine gave the step another number than expected")
)

// mismatchError says which fields differ. It never carries values. For a
// published version it also says which version was published: the version stays
// in AWS and its number is not stored in the ledger, so cleanup (X9) cannot see it.
type mismatchError struct {
	kind    error
	fields  []string
	version string
}

func (e *mismatchError) Error() string {
	if e.version != "" {
		return fmt.Sprintf("%v: %v (version %s stays published and is not recorded)", e.kind, e.fields, e.version)
	}
	return fmt.Sprintf("%v: %v", e.kind, e.fields)
}
func (e *mismatchError) Unwrap() error { return e.kind }

// safeError is an error from AWS whose text is not used: AWS messages can quote
// what was sent (an InvalidParameterValue on the environment can cite a value),
// and error text reaches spans and the ledger. Error() is the operation and the
// error CODE only; Unwrap keeps the original for classification (errors.As,
// ClassifyError, the engine's 412 check).
type safeError struct {
	op  string
	err error
}

func (e *safeError) Error() string { return e.op + ": " + errorCode(e.err) }
func (e *safeError) Unwrap() error { return e.err }

func errorCode(err error) string {
	var api smithy.APIError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.As(err, &api):
		return api.ErrorCode()
	}
	return fmt.Sprintf("%T", err)
}

func safe(op string, err error) error {
	if err == nil {
		return nil
	}
	var se *safeError
	if errors.As(err, &se) {
		return err
	}
	return &safeError{op: op, err: err}
}

// unknownAfterCall marks a failure that happened after a mutating call was
// accepted (a failed read, a wait that ran out): AWS may have applied the change,
// so the engine must leave the step UNKNOWN and verify, never close it FAILED.
// The original error is NOT wrapped: only its code is shown.
func unknownAfterCall(what string, err error) error {
	return fmt.Errorf("%w: %s: %s", engine.ErrResultUnknown, what, errorCode(err))
}

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrInvalidParams), errors.Is(err, ErrUpdateFailed), errors.Is(err, ErrLatestMismatch), errors.Is(err, ErrPublishedMismatch), errors.Is(err, ErrEnvironmentUnreadable), errors.Is(err, ErrSeqMismatch):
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
