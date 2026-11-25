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
	// ADOPTED). A re-run of something already finished does not deploy again;
	// report Op.Status and Op.ClosedGeneration.
	RequestDone
	// RequestInProgress: the OP is held by a live lease: another run is
	// executing it. Report "already running in run RunID" and stop (CH-04.8).
	RequestInProgress
	// RequestOrphan: the row exists but its OperationID points at no OP: the
	// request was registered and the OP was never created (only possible when
	// the two are not created in one transaction). The caller decides; the
	// store never deletes the row.
	RequestOrphan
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
	case RequestInProgress:
		return "IN_PROGRESS"
	case RequestOrphan:
		return "ORPHAN"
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
	// when the op was closed, or STATE does not exist). For RequestResume with
	// an expired lease, State.LeaseRunID and State.LeaseOwner say who held it
	// before: the takeover (S6) asks GitHub about that run.
	State model.State
	// RunID is the live lease holder's "<run>/<attempt>" (RequestInProgress only).
	RunID string
	// LeaseExpiresAt is when that lease expires, epoch milliseconds
	// (RequestInProgress only).
	LeaseExpiresAt int64
}

// ResolveRequest classifies REQUEST#<hash> with consistent reads (rule 3). It
// writes nothing.
//
//   - no REQUEST row: RequestNew.
//   - row whose OP does not exist: RequestOrphan.
//   - OP closed (Op.Status.IsFinal): RequestDone.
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
func (s *Store) ResolveRequest(ctx context.Context, pk, hash string) (RequestResolution, error) {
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
	res := RequestResolution{Hash: hash, OperationID: req.OperationID}

	op, err := s.GetOp(ctx, pk, req.OperationID)
	if errors.Is(err, ErrNotFound) {
		res.Class = RequestOrphan
		return res, nil
	}
	if err != nil {
		return RequestResolution{}, err
	}
	res.Op = op
	if op.Status.IsFinal() {
		res.Class = RequestDone
		return res, nil
	}

	st, err := s.GetState(ctx, pk)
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
