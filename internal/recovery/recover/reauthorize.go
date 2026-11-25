package recover

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Reauthorize errors. All work with errors.Is.
var (
	// ErrLeaseMismatch: the caller's fence is not the lease in STATE.
	ErrLeaseMismatch = errors.New("recover: lease does not match STATE")
	// ErrNotReauthorizable: only a PENDING, FORWARD DEPLOY (nothing applied in
	// AWS yet) can be rebased.
	ErrNotReauthorizable = errors.New("recover: op cannot be reauthorized")
	// ErrAuthorizationRecorded: the op already has an authorization record
	// (adoptActor/adoptReason) that is not this one; it is never overwritten.
	ErrAuthorizationRecorded = errors.New("recover: op already has an authorization record")
	// ErrReauthorizeConflict: the OP or STATE changed between the read and the
	// write (another reauthorize, another deploy closing, a lease change). Read
	// again and decide; nothing was written.
	ErrReauthorizeConflict = errors.New("recover: op or state changed concurrently")
)

// ReauthorizeStore is what Reauthorize needs from the store; *store.Store fits.
type ReauthorizeStore interface {
	GetState(ctx context.Context, pk string) (model.State, error)
	GetOp(ctx context.Context, pk, opID string) (model.Op, error)
	Transact(ctx context.Context, ws ...store.Write) error
}

// ReauthorizeInput is the request of the `reauthorize` command.
type ReauthorizeInput struct {
	PK     string      // SERVICE#<acct>#<region>#<service>#<stage>
	OpID   string      // the op whose package is wanted on purpose
	Actor  string      // who authorizes (required)
	Reason string      // why (required; blank is an input error)
	Fence  store.Fence // the lease identity the caller sees in STATE (zero = no lease)
}

// ReauthorizeResult says what happened.
type ReauthorizeResult struct {
	PreviousBase int64 // OP.baseGeneration before
	NewBase      int64 // OP.baseGeneration after (STATE.generation)
	Changed      bool  // false: the op already was at the current generation, nothing written
}

// Reauthorize is the logic of the `reauthorize` command (SPEC #caos CH-01.4 and
// CH-04.2): the operator wants a package that was prepared before another deploy
// closed. It does not rebuild anything and does not touch AWS: it re-bases the
// OP to the current STATE.generation, so the generation rule
// (planner.CheckGeneration) passes on the next run, and it records who and why.
//
// Rule, exactly:
//
//  1. Actor and Reason are required and not blank (store.ErrInvalidInput).
//  2. Read STATE and the OP (consistent reads). The caller's Fence must equal
//     STATE's leaseOwner/leaseEpoch (ErrLeaseMismatch): an old epoch or another
//     owner's lease never reauthorizes.
//  3. Only a PENDING, FORWARD DEPLOY (nothing applied yet) can be rebased
//     (ErrNotReauthorizable).
//  4. planner.CheckGeneration decides: equal is a no-op (Changed=false, no
//     write); base > current is planner.ErrGenerationIntegrity and is never
//     reauthorized; base < current continues.
//  5. One Transact: UpdateRow on the OP (revision = the one read) setting
//     baseGeneration = current, adoptActor = Actor and adoptReason = a text that
//     starts with "reauthorize" and carries both generations and the reason; and
//     a Check on STATE (generation = current, leaseOwner and leaseEpoch = Fence).
//     If anything moved, the transaction is rejected and the error is
//     ErrReauthorizeConflict (errors.Is also store.ErrTransactionCanceled).
//     Of two concurrent reauthorize, one wins; the other sees the new revision.
//
// Record: the model has no reauthorize fields, so the record lives in
// OP.adoptActor/adoptReason, prefixed "reauthorize" so it is not mistaken for an
// adopt. An op that already has a different record is refused
// (ErrAuthorizationRecorded) rather than overwritten. A dedicated field or step
// is a contract change requested from K0.
func Reauthorize(ctx context.Context, st ReauthorizeStore, in ReauthorizeInput) (ReauthorizeResult, error) {
	if err := validateReauthorize(in); err != nil {
		return ReauthorizeResult{}, err
	}
	state, err := st.GetState(ctx, in.PK)
	if err != nil {
		return ReauthorizeResult{}, fmt.Errorf("reauthorize: read state: %w", err)
	}
	op, err := st.GetOp(ctx, in.PK, in.OpID)
	if err != nil {
		return ReauthorizeResult{}, fmt.Errorf("reauthorize: read op: %w", err)
	}
	if state.LeaseOwner != in.Fence.Owner || state.LeaseEpoch != in.Fence.Epoch {
		return ReauthorizeResult{}, fmt.Errorf("%w: caller sees %q/%d, STATE has %q/%d",
			ErrLeaseMismatch, in.Fence.Owner, in.Fence.Epoch, state.LeaseOwner, state.LeaseEpoch)
	}
	if op.Kind != model.OpKindDeploy || op.Direction != model.DirectionForward || op.Status != model.OpPending {
		return ReauthorizeResult{}, fmt.Errorf("%w: %s %s %s (only a PENDING FORWARD DEPLOY, nothing applied in AWS yet)",
			ErrNotReauthorizable, op.Kind, op.Direction, op.Status)
	}
	res := ReauthorizeResult{PreviousBase: op.BaseGeneration, NewBase: state.Generation}
	switch err := planner.CheckOpGeneration(op, state); {
	case err == nil:
		res.NewBase = op.BaseGeneration
		return res, nil
	case !errors.Is(err, planner.ErrStalePackage):
		return ReauthorizeResult{}, err
	}

	record := fmt.Sprintf("reauthorize base generation %d -> %d: %s", op.BaseGeneration, state.Generation, strings.TrimSpace(in.Reason))
	actor := strings.TrimSpace(in.Actor)
	if (op.AdoptActor != "" || op.AdoptReason != "") && (op.AdoptActor != actor || op.AdoptReason != record) {
		return ReauthorizeResult{}, fmt.Errorf("%w: by %q", ErrAuthorizationRecorded, op.AdoptActor)
	}

	opKey := model.Key{PK: in.PK, SK: model.OpSK(in.OpID)}
	stateKey := model.Key{PK: in.PK, SK: model.SKState}
	err = st.Transact(ctx,
		store.UpdateRow(opKey, op.Revision, []store.Change{
			store.Set("baseGeneration", state.Generation),
			store.Set("adoptActor", actor),
			store.Set("adoptReason", record),
		}),
		store.Check(stateKey, store.And(
			store.Eq("generation", state.Generation),
			store.Eq("leaseOwner", in.Fence.Owner),
			store.Eq("leaseEpoch", in.Fence.Epoch),
		)),
	)
	if err != nil {
		if errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) {
			return ReauthorizeResult{}, fmt.Errorf("%w: %w", ErrReauthorizeConflict, err)
		}
		return ReauthorizeResult{}, fmt.Errorf("reauthorize: %w", err)
	}
	res.Changed = true
	return res, nil
}

func validateReauthorize(in ReauthorizeInput) error {
	switch {
	case strings.TrimSpace(in.PK) == "":
		return fmt.Errorf("%w: reauthorize needs the service partition", store.ErrInvalidInput)
	case strings.TrimSpace(in.OpID) == "":
		return fmt.Errorf("%w: reauthorize needs the op id", store.ErrInvalidInput)
	case strings.TrimSpace(in.Actor) == "":
		return fmt.Errorf("%w: reauthorize needs who authorizes (actor)", store.ErrInvalidInput)
	case strings.TrimSpace(in.Reason) == "":
		return fmt.Errorf("%w: reauthorize needs a reason; a package is not reauthorized without one", store.ErrInvalidInput)
	}
	return nil
}
