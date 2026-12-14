package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// RequestClass says what a deploy request is, as seen by a run that holds it.
type RequestClass int

// Request classes.
const (
	// RequestNew: no REQUEST row. Nothing was ever started for this id; the
	// caller creates the OP and registers the request (CreateRequestWrite).
	RequestNew RequestClass = iota + 1
	// RequestResume: the row exists, its OP is not closed and nobody holds it
	// right now: resume OperationID instead of opening another operation.
	RequestResume
	// RequestDone: the OP is closed (SUCCEEDED, ROLLED_BACK, CANCELLED or
	// ADOPTED; FAILED is RequestFailed). A re-run of something already finished does not deploy again;
	// report Op.Status and Op.ClosedGeneration.
	RequestDone
	// RequestFailed (contract-12): the OP ended FAILED (a forward deploy that
	// changed no traffic). It is NEVER RequestDone and a re-run must never exit
	// 0: report FailReason and FailedStep, exit with an error. The service is
	// AVAILABLE and the generation did not move; starting a new attempt for the
	// same request needs the REQUEST row replaced (see CONTRACTS, "Re-run of a
	// FAILED op"); this store does not do it.
	RequestFailed
	// RequestInProgress: the OP is held by a live lease: another run is
	// executing it. Report "already running in run RunID" and stop (CH-04.8).
	RequestInProgress
	// RequestOrphan: the row exists but its OperationID points at no OP: the
	// request was registered and the OP was never created (only possible when
	// the two are not created in one transaction). The caller decides; the
	// store never deletes the row.
	RequestOrphan
	// RequestPackageMismatch: the same request id now comes with another
	// package. The existing OP (open or closed) has a non-empty PackageRef
	// different from the expected one (WithExpectedPackage). Resuming would
	// deploy the old package silently and Done would hide that the new one never
	// shipped: the caller reports it. See RequestResolution.ExpectedPackage.
	RequestPackageMismatch
)

// String implements fmt.Stringer.
func (c RequestClass) String() string {
	switch c {
	case RequestNew:
		return "NEW"
	case RequestResume:
		return "RESUME"
	case RequestDone:
		return "DONE"
	case RequestFailed:
		return "FAILED"
	case RequestInProgress:
		return "IN_PROGRESS"
	case RequestOrphan:
		return "ORPHAN"
	case RequestPackageMismatch:
		return "PACKAGE_MISMATCH"
	}
	return fmt.Sprintf("RequestClass(%d)", int(c))
}

// RequestResolution is the typed answer of ResolveRequest.
type RequestResolution struct {
	Class RequestClass
	// Hash is the REQUEST hash that was resolved.
	Hash string
	// OperationID is the operation the request points at (empty for RequestNew).
	OperationID string
	// Op is the OP row for Resume, Done and InProgress (zero for New and Orphan).
	Op model.Op
	// State is the STATE row read to decide between Resume and InProgress (zero
	// when the op was closed, or STATE does not exist). In RequestResume it can
	// belong to ANOTHER op (an expired lease of a different operation) and then
	// it is no use for the takeover of this one: check State.ActiveOperationID
	// == OperationID before using State.LeaseRunID or State.LeaseOwner (the
	// takeover, S6, asks GitHub about that run).
	State model.State
	// FailReason and FailedStep are the OP's (RequestFailed only).
	FailReason model.FailReason
	FailedStep int64
	// RunID is the live lease holder's "<run>/<attempt>" (RequestInProgress only).
	RunID string
	// LeaseExpiresAt is when that lease expires, epoch milliseconds
	// (RequestInProgress only).
	LeaseExpiresAt int64
	// ExpectedPackage is the package ref the caller expected (RequestPackageMismatch
	// only); the one found is Op.PackageRef.
	ExpectedPackage string
}

// ResolveOption tunes ResolveRequest.
type ResolveOption func(*resolveConfig)

type resolveConfig struct {
	expectedPackage string
}

// WithExpectedPackage makes ResolveRequest compare the existing OP's PackageRef
// with ref: a non-empty PackageRef that differs gives RequestPackageMismatch,
// for an open or a closed OP. An empty PackageRef (not fixed yet) never
// mismatches, and without the option nothing is compared.
func WithExpectedPackage(ref string) ResolveOption {
	return func(c *resolveConfig) { c.expectedPackage = ref }
}

// ResolveRequest classifies REQUEST#<hash> with consistent reads (rule 3). It
// writes nothing.
//
//   - no REQUEST row: RequestNew.
//   - row whose OP does not exist: RequestOrphan.
//   - OP FAILED: RequestFailed (never RequestDone).
//   - any other closed OP (Op.Status.IsFinal): RequestDone.
//   - otherwise, if STATE.activeOperationId is this operation, STATE has a
//     leaseOwner and leaseExpiresAt is later than now: RequestInProgress with
//     State.LeaseRunID as RunID. Both a missing STATE and an expired, released
//     or foreign lease give RequestResume. A lease held for another operation
//     is not this request's business: the reservation (S2) rejects a new
//     request on a busy service ("busy with deploy X"); a request that already
//     owns an open OP resumes it and S2/S6 acquire or take over the lease.
//
// The reads are not one snapshot: between the REQUEST read and the OP read a
// creator that writes them in two steps can show a transient RequestOrphan; one
// transaction (CreateRequestWrite with Create(OP)) removes it. The answer is a
// photograph: whoever acts on RequestResume still has to win the lease (S2), which
// is what makes two simultaneous re-runs safe (CH-04.8).
//
// Notes for G1:
//   - RequestDone is not success: ROLLED_BACK and CANCELLED are final too. G1
//     decides the exit code from Op.Status.
//   - RequestOrphan does not block the service, but it blocks that request id
//     forever if G1 treats it as an error. Recommended: create the OP with that
//     OperationID and the reservation in one transaction, or fail with an
//     actionable message.
//   - OperationIDs must be unique per run. If they were derived from the hash,
//     two simultaneous re-runs would both "win" by equality.
//   - WithExpectedPackage is the defence against the same id with another
//     package (see RequestHash).
func (s *Store) ResolveRequest(ctx context.Context, pk, hash string, opts ...ResolveOption) (res RequestResolution, err error) {
	defer func() {
		if err == nil {
			traceRequest(ctx, hash, res.OperationID, res.Class == RequestResume)
		}
	}()
	var cfg resolveConfig
	for _, o := range opts {
		o(&cfg)
	}
	if hash == "" {
		return RequestResolution{}, fmt.Errorf("%w: empty request hash", ErrInvalidInput)
	}
	req, err := s.GetRequest(ctx, pk, hash)
	if errors.Is(err, ErrNotFound) {
		return RequestResolution{Class: RequestNew, Hash: hash}, nil
	}
	if err != nil {
		return RequestResolution{}, err
	}
	res = RequestResolution{Hash: hash, OperationID: req.OperationID}

	op, err := s.GetOp(ctx, pk, req.OperationID)
	if errors.Is(err, ErrNotFound) {
		res.Class = RequestOrphan
		return res, nil
	}
	if err != nil {
		return RequestResolution{}, err
	}
	res.Op = op
	if cfg.expectedPackage != "" && op.PackageRef != "" && op.PackageRef != cfg.expectedPackage {
		res.Class = RequestPackageMismatch
		res.ExpectedPackage = cfg.expectedPackage
		return res, nil
	}
	if op.Status == model.OpFailed {
		res.Class, res.FailReason, res.FailedStep = RequestFailed, op.FailReason, op.FailedStep
		return res, nil
	}
	if op.Status.IsFinal() {
		res.Class = RequestDone
		return res, nil
	}

	st, err := s.GetStateRaw(ctx, pk)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return RequestResolution{}, err
	}
	res.State = st
	res.Class = RequestResume
	if st.ActiveOperationID == req.OperationID && st.LeaseOwner != "" && st.LeaseExpiresAt > s.NowMillis() {
		res.Class = RequestInProgress
		res.RunID = st.LeaseRunID
		res.LeaseExpiresAt = st.LeaseExpiresAt
	}
	return res, nil
}
