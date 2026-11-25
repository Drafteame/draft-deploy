package store

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"syscall"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// WriteInfo says what a write did, for the caller that owns the span (X1, S2,
// S5, G1) to annotate it: telemetry.Annotate(ctx, telemetry.DBInfo{OwnWrite:
// i.OwnReplay, TransactionItems: int64(i.Items), ...}). The store emits no span
// of its own.
type WriteInfo struct {
	// OwnReplay is true when the write did not apply now because it had already
	// been applied by this same write (rule 4: a lost response); the call returned
	// success. False for a plain success and for any failure.
	OwnReplay bool
	// Items is the number of writes sent: 1 for DoInfo, len(ws) for TransactInfo.
	// 0 when the call was refused before reaching DynamoDB.
	Items int
}

// ErrResultUnknown is wrapped by the error of a write that may or may not have
// been applied: a 5xx, a timeout or deadline, or a connection that broke after
// the dial (reset, broken pipe, EOF). Not a dial failure, not context.Canceled and
// not the failure of the read the store makes to check for its own replay. Retrying through the same
// Write resolves it (the own-write criterion). It is not a verdict on the data
// (it is never ErrConditionFailed or ErrTransactionCanceled), and the class of
// such an error in telemetry is lost_response.
var ErrResultUnknown = errors.New("store: write result unknown")

// wrapWriteError wraps a DynamoDB error of a write with the operation, and with
// ErrResultUnknown when the write may have been applied.
func wrapWriteError(op string, err error) error {
	if resultUnknown(err) {
		return &unknownError{op: op, err: err}
	}
	return &wrappedError{op: op, err: err}
}

type wrappedError struct {
	op  string
	err error
}

func (e *wrappedError) Error() string { return e.op + ": " + e.err.Error() }
func (e *wrappedError) Unwrap() error { return e.err }

type unknownError struct {
	op  string
	err error
}

func (e *unknownError) Error() string { return e.op + ": " + e.err.Error() }
func (e *unknownError) Unwrap() []error {
	return []error{ErrResultUnknown, e.err}
}

// retryableCancelError is a transaction canceled for a retryable reason next to
// (or instead of) a failed condition. It stays untyped for the caller but keeps
// the class of the retryable reason for telemetry, so it is never reported as
// conditional_failed.
type retryableCancelError struct {
	op    string
	err   error
	class string
}

func (e *retryableCancelError) Error() string { return e.op + ": " + e.err.Error() }
func (e *retryableCancelError) Unwrap() error { return e.err }

// cancelClass picks the class of the retryable reasons: conflict, then throttle,
// then validation.
func cancelClass(rs []types.CancellationReason) string {
	has := func(codes ...string) bool {
		for _, r := range rs {
			for _, c := range codes {
				if aws.ToString(r.Code) == c {
					return true
				}
			}
		}
		return false
	}
	switch {
	case has("TransactionConflict"):
		return telemetry.ClassConflict
	case has("ThrottlingError", "ProvisionedThroughputExceeded"):
		return telemetry.ClassThrottle
	case has("ValidationError"):
		return telemetry.ClassValidation
	}
	return telemetry.ClassUnknown
}

// resultUnknown: the request may have been sent and applied without us hearing.
// Conservative on purpose: an error counts only if the write could really have
// reached the service. Included: a 5xx, a timeout or deadline, a connection that
// broke after the dial (reset, broken pipe, EOF, unexpected EOF, any other
// net.OpError that is not a dial). Excluded: context.Canceled (class canceled),
// a dial failure (nothing was sent), throttling and every definite rejection.
// A write error before the request was fully sent is also marked unknown: the
// direction is safe (a retry resolves it through the own-write criterion).
func resultUnknown(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return false
	}
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) && status.HTTPStatusCode() >= 500 {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	return op != nil
}

// recordOwnWrite records the catalog event own_write_recognized on the span in
// ctx (a no-op without one).
func recordOwnWrite(ctx context.Context) {
	telemetry.Event(ctx, telemetry.EventOwnWriteRecognized, telemetry.DBInfo{OwnWrite: true})
}

func init() {
	telemetry.RegisterLostResponse(ErrResultUnknown)
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		var rc *retryableCancelError
		switch {
		case errors.As(err, &rc):
			return rc.class, true
		case errors.Is(err, ErrConditionFailed), errors.Is(err, ErrTransactionCanceled):
			return telemetry.ClassConditionalFailed, true
		case errors.Is(err, ErrNotFound):
			return telemetry.ClassNotFound, true
		case errors.Is(err, ErrInvalidInput):
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}
