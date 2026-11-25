package store

import (
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Sentinel errors. Test them with errors.Is; get the detail with errors.As.
//
// Transient failures (throttling, 5xx, timeouts, an ambiguous lost response)
// are NOT typed here: the primitives return them wrapped with the operation
// ("store: update OP#x: ...") so the caller can retry. The retry policy belongs
// to the step engine (X1); the AWS SDK already retries before the error
// reaches the store.
var (
	// ErrNotFound: a read found no row.
	ErrNotFound = errors.New("store: row not found")
	// ErrConditionFailed: a condition failed and the write was not our own.
	// The concrete error is *ConditionFailedError and carries the current row.
	ErrConditionFailed = errors.New("store: condition failed")
	// ErrTransactionCanceled: a transaction was canceled by a condition and
	// was not a replay of our own. The concrete error is
	// *TransactionCanceledError and carries the reason of every operation.
	ErrTransactionCanceled = errors.New("store: transaction canceled")
	// ErrInvalidInput: the caller asked for something the store refuses before
	// calling DynamoDB (bad key, unknown attribute, duplicate item in a
	// transaction, more than 100 operations, ...).
	ErrInvalidInput = errors.New("store: invalid input")
)

// ConditionFailedError is returned when a conditional write fails and the row
// DynamoDB returned (ReturnValuesOnConditionCheckFailure=ALL_OLD) is not the
// result of this same write (see the "own write" criterion in the package doc).
//
// errors.Is(err, ErrConditionFailed) is true. When Current is nil the row does
// not exist and errors.Is(err, ErrNotFound) is also true.
type ConditionFailedError struct {
	Key model.Key
	// Current is the row as it is now, or nil when it does not exist. The
	// caller decides what to do with it (resume, report busy, retry with the
	// new revision).
	Current map[string]types.AttributeValue
}

// Error implements error.
func (e *ConditionFailedError) Error() string {
	if e.Current == nil {
		return fmt.Sprintf("store: condition failed on %s %s: row does not exist", e.Key.PK, e.Key.SK)
	}
	return fmt.Sprintf("store: condition failed on %s %s: the row changed", e.Key.PK, e.Key.SK)
}

// Is makes errors.Is match ErrConditionFailed, and ErrNotFound for a missing row.
func (e *ConditionFailedError) Is(target error) bool {
	return target == ErrConditionFailed || (target == ErrNotFound && e.Current == nil)
}

// Decode unmarshals the current row into out (a *model.State, *model.Op, ...).
func (e *ConditionFailedError) Decode(out any) error {
	if e.Current == nil {
		return ErrNotFound
	}
	return unmarshalRow(e.Current, out)
}

// DynamoDB cancellation codes the store looks at.
const (
	codeConditionalCheckFailed = "ConditionalCheckFailed"
	codeNone                   = "None"
)

// OpReason is why one operation of a transaction did not apply.
type OpReason struct {
	// Index is the position of the operation in the Transact call.
	Index int
	Key   model.Key
	// Code is the DynamoDB cancellation code: "None" (this operation was fine,
	// another one failed), "ConditionalCheckFailed", "TransactionConflict",
	// "ThrottlingError", "ValidationError", ...
	Code    string
	Message string
	// Item is the row as it is now (only for ConditionalCheckFailed, nil when
	// the row does not exist).
	Item map[string]types.AttributeValue
}

// ConditionFailed reports whether the operation failed its condition.
func (r OpReason) ConditionFailed() bool { return r.Code == codeConditionalCheckFailed }

// Decode unmarshals the current row of a failed operation into out.
func (r OpReason) Decode(out any) error {
	if r.Item == nil {
		return ErrNotFound
	}
	return unmarshalRow(r.Item, out)
}

// TransactionCanceledError is returned when a Transact call is canceled by at
// least one failed condition and the transaction is not a replay of our own.
// Nothing was written. errors.Is(err, ErrTransactionCanceled) is true.
type TransactionCanceledError struct {
	// Reasons has one entry per operation, in call order.
	Reasons []OpReason
	// Cause is the error DynamoDB returned.
	Cause error
}

// Error implements error.
func (e *TransactionCanceledError) Error() string {
	msg := "store: transaction canceled"
	for _, r := range e.Reasons {
		if r.Code != "None" {
			msg += fmt.Sprintf("; op %d (%s %s): %s", r.Index, r.Key.PK, r.Key.SK, r.Code)
		}
	}
	return msg
}

// Is makes errors.Is match ErrTransactionCanceled.
func (e *TransactionCanceledError) Is(target error) bool { return target == ErrTransactionCanceled }

// Unwrap returns the DynamoDB error.
func (e *TransactionCanceledError) Unwrap() error { return e.Cause }
