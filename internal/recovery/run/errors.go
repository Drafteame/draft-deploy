package run

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of Run; distinguish them with errors.Is / errors.As.
var (
	// ErrBusy: another run holds the service or this very request.
	ErrBusy = errors.New("run: the service is busy")
	// ErrServiceBlocked: a previous operation left the service BLOCKED.
	ErrServiceBlocked = errors.New("run: the service is blocked by an earlier operation")
	// ErrPackageMismatch: the request id was used with another package.
	ErrPackageMismatch = errors.New("run: request id already used with another package")
	// ErrPackage: the package cannot be used (see PackageError.Reason).
	ErrPackage = errors.New("run: package unusable")
	// ErrInvalidInput: bad Input or Deps. Nothing was read or written.
	ErrInvalidInput = errors.New("run: invalid input")
	// ErrInvalidPlanOrder: the order of the planned steps cannot work in AWS.
	ErrInvalidPlanOrder = errors.New("run: invalid plan order")
	// ErrIncompleteSnapshot: the observation lacks fields the complete
	// baseline configuration of a function needs (L1 round pending).
	ErrIncompleteSnapshot = errors.New("run: observed snapshot is incomplete")
	// ErrRenewalFailed is the cancel cause when the lease could not be renewed
	// in time.
	ErrRenewalFailed = errors.New("run: lease could not be renewed in time")
	// ErrBlocked: the run wrote a block (OP and STATE BLOCKED); Cause says why.
	ErrBlocked = errors.New("run: operation blocked")
)

// BusyError names who holds the service, when known.
type BusyError struct {
	OpID  string
	RunID string
	// LeaseExpiresAt is epoch ms, 0 when unknown.
	LeaseExpiresAt int64
	// Waited is how long --wait-busy waited before giving up (0: it did not wait). LeaseExpired is true when the wait ended
	// because the holder's lease ran out while the operation stayed open: nobody is running it, waiting longer is useless.
	Waited       time.Duration
	LeaseExpired bool
	// Interrupted: the operation was left open by a run that stopped at a clean cut and nobody runs it (DEV-1521). RunID is
	// then the run that stopped, and Commit the commit it was deploying (empty when unknown). Resume or takeover frees it.
	Interrupted bool
	Commit      string
}

func (e *BusyError) Error() string {
	return fmt.Sprintf("%v: operation %q is running in run %q", ErrBusy, e.OpID, e.RunID)
}

// Is makes errors.Is(err, ErrBusy) true.
func (e *BusyError) Is(t error) bool { return t == ErrBusy }

// blockDetailOf is the line OP.blockDetail keeps of what blocked an operation: today the drift (function, field, old and new value).
func blockDetailOf(cause error) string {
	var d *planner.DriftError
	if errors.As(cause, &d) {
		return d.Summary()
	}
	return ""
}

// ServiceBlockedError names the blocking operation. Reason and Detail are what that operation recorded when it was blocked (empty
// for an operation written before the ledger kept them, or when it could not be read).
type ServiceBlockedError struct {
	OpID   string
	Reason model.BlockReason
	Detail string
}

func (e *ServiceBlockedError) Error() string {
	if e.Reason == model.BlockDrift {
		detail := e.Detail
		if detail == "" {
			detail = "AWS changed outside draft-deploy"
		}
		return fmt.Sprintf("%v: operation %q is blocked by a drift: %s. To continue: run adopt with a --reason and deploy again", ErrServiceBlocked, e.OpID, detail)
	}
	return fmt.Sprintf("%v: operation %q; run `status` to see why and the command to continue", ErrServiceBlocked, e.OpID)
}

// Is makes errors.Is(err, ErrServiceBlocked) true.
func (e *ServiceBlockedError) Is(t error) bool { return t == ErrServiceBlocked }

// PackageMismatchError says which package the request already points at.
type PackageMismatchError struct {
	OpID     string
	Existing string
	Expected string
}

func (e *PackageMismatchError) Error() string {
	return fmt.Sprintf("%v: operation %q was started with %s, this run brings %s; use a new request id", ErrPackageMismatch, e.OpID, e.Existing, e.Expected)
}

// Is makes errors.Is(err, ErrPackageMismatch) true.
func (e *PackageMismatchError) Is(t error) bool { return t == ErrPackageMismatch }

// PackageError is a package that cannot be used. Reason is the block code the
// caller reports (CONTRACTS: ErrManifestVersion -> INCOMPATIBLE_EXECUTOR, every
// other verification failure -> ARTIFACT_UNAVAILABLE). No OP exists yet, so
// nothing is written: the caller only reports the reason.
type PackageError struct {
	Reason model.BlockReason
	Cause  error
}

func (e *PackageError) Error() string {
	return fmt.Sprintf("%v (%s): %v", ErrPackage, e.Reason, e.Cause)
}

// Unwrap exposes the pkgstore error.
func (e *PackageError) Unwrap() error { return e.Cause }

// Is makes errors.Is(err, ErrPackage) true.
func (e *PackageError) Is(t error) bool { return t == ErrPackage }

// IncompleteSnapshotError lists the fields the observation did not bring.
type IncompleteSnapshotError struct {
	Function string
	Missing  []string
}

func (e *IncompleteSnapshotError) Error() string {
	return fmt.Sprintf("%v: function %q lacks %s (the L1 round that reads them is pending)", ErrIncompleteSnapshot, e.Function, strings.Join(e.Missing, ", "))
}

// Is makes errors.Is(err, ErrIncompleteSnapshot) true.
func (e *IncompleteSnapshotError) Is(t error) bool { return t == ErrIncompleteSnapshot }

// BlockedError is returned when Run wrote a block: the OP and STATE are BLOCKED
// with Reason before any AWS change (drift, a failed check...).
type BlockedError struct {
	OpID   string
	Reason model.BlockReason
	Cause  error
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("%v (%s, op %s): %v", ErrBlocked, e.Reason, e.OpID, e.Cause)
}

// Unwrap exposes the cause (for example *planner.DriftError).
func (e *BlockedError) Unwrap() error { return e.Cause }

// Is makes errors.Is(err, ErrBlocked) true.
func (e *BlockedError) Is(t error) bool { return t == ErrBlocked }

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrBusy), errors.Is(err, ErrServiceBlocked), errors.Is(err, ErrPackageMismatch):
			return telemetry.ClassConflict, true
		case errors.Is(err, ErrInvalidInput), errors.Is(err, ErrIncompleteSnapshot), errors.Is(err, ErrInvalidPlanOrder):
			return telemetry.ClassValidation, true
		case errors.Is(err, ErrRenewalFailed):
			return telemetry.ClassTimeout, true
		}
		return "", false
	})
}
