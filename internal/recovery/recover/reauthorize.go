package recover

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Reauthorize errors. All work with errors.Is.
var (
	// ErrReauthorizeInput: missing or blank actor, reason, op or partition
	// (also store.ErrInvalidInput). Class validation in traces.
	ErrReauthorizeInput = errors.New("recover: invalid reauthorize input")
	// ErrLeaseMismatch: the caller's fence is not the lease in STATE.
	ErrLeaseMismatch = errors.New("recover: lease does not match STATE")
	// ErrNotReauthorizable: only a PENDING, FORWARD DEPLOY (nothing applied in
	// AWS yet) can be rebased.
	ErrNotReauthorizable = errors.New("recover: op cannot be reauthorized")
	// ErrAuthorizationRecorded: the op already has a reauthorization record
	// (reauthorizedBy); it is never overwritten. Second reauthorization: another
	// deploy closed again after the first one, so the package is stale again.
	// The path is not to re-authorize the same op twice but to `cancel` it (it
	// changed nothing in AWS) and run a new deploy, which gets a fresh base.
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
	PK     string // SERVICE#<acct>#<region>#<service>#<stage>
	OpID   string // the op whose package is wanted on purpose
	Actor  string // who authorizes (required)
	Reason string // why (required; blank is an input error)
	// Fence is the lease identity the caller believes is current in STATE: owner
	// AND epoch must both equal STATE's (a zero Fence means "STATE has no
	// lease"). reauthorize does not acquire a lease and touches no AWS; the fence
	// only guarantees the caller is not acting on a view where someone else
	// holds, or has taken over, the service. The same identity is re-checked
	// inside the transaction.
	Fence store.Fence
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
//     baseGeneration = current, reauthorizedBy = Actor, reauthorizeReason = Reason and
//     reauthorizedFromGeneration = the previous base (never 0: generations start at 1); and
//     a Check on STATE (generation = current, leaseOwner and leaseEpoch = Fence).
//     If anything moved, the transaction is rejected and the error is
//     ErrReauthorizeConflict (errors.Is also store.ErrTransactionCanceled).
//     Of two concurrent reauthorize, one wins; the other sees the new revision.
//
// Telemetry: span recovery.reauthorize (common attributes of the op and the new
// base generation; error classified by error.class). Actor and reason are NOT
// span attributes: the closed catalog has no key for them and they are free text
// (they live in the OP row, the audit record).
//
// A second reauthorization of the same op is confirmed behavior. Today `cancel`
// only cancels ops that did not touch AWS and is disabled until a lease primitive
// exists, so the only path to a newer base is that cancel (once enabled) plus a
// new deploy; meanwhile the op stays PENDING with its first reauthorization.
//
// Second reauthorization: refused with ErrAuthorizationRecorded, whose message
// and doc give the path (cancel the op and deploy again). Resume must replan a
// reauthorized op: planner.NeedsReplan(op).
//
// Record: OP.reauthorizedBy/reauthorizeReason/reauthorizedFromGeneration, apart
// from adoptActor/adoptReason, which are never touched: an op with an adopt
// already recorded can be reauthorized and keeps both. An op that already has a
// reauthorization record is refused (ErrAuthorizationRecorded), not overwritten.
func Reauthorize(ctx context.Context, st ReauthorizeStore, in ReauthorizeInput) (res ReauthorizeResult, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanReauthorize)
	defer telemetry.EndWith(end, &err)()
	return reauthorize(ctx, st, in)
}

func reauthorize(ctx context.Context, st ReauthorizeStore, in ReauthorizeInput) (ReauthorizeResult, error) {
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
	telemetry.Annotate(ctx, telemetry.RunInfo{
		Command: telemetry.CommandReauthorize, OpID: in.OpID, OpKind: op.Kind, Direction: op.Direction,
		BaseGeneration: op.BaseGeneration,
	})
	res := ReauthorizeResult{PreviousBase: op.BaseGeneration, NewBase: state.Generation}
	switch err := planner.CheckOpGeneration(op, state); {
	case err == nil:
		res.NewBase = op.BaseGeneration
		return res, nil
	case !errors.Is(err, planner.ErrStalePackage):
		return ReauthorizeResult{}, err
	}

	if op.ReauthorizedBy != "" {
		return ReauthorizeResult{}, fmt.Errorf("%w: by %q from generation %d; to use a newer base, cancel this op and run a new deploy (cancel is disabled until the lease primitive exists)", ErrAuthorizationRecorded, op.ReauthorizedBy, op.ReauthorizedFromGeneration)
	}
	actor := strings.TrimSpace(in.Actor)
	reason := strings.TrimSpace(in.Reason)

	opKey := model.Key{PK: in.PK, SK: model.OpSK(in.OpID)}
	stateKey := model.Key{PK: in.PK, SK: model.SKState}
	err = st.Transact(ctx,
		store.UpdateRow(opKey, op.Revision, []store.Change{
			store.Set("baseGeneration", state.Generation),
			store.Set("reauthorizedBy", actor),
			store.Set("reauthorizeReason", reason),
			store.Set("reauthorizedFromGeneration", op.BaseGeneration),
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
	telemetry.Annotate(ctx, telemetry.RunInfo{BaseGeneration: res.NewBase})
	return res, nil
}

func validateReauthorize(in ReauthorizeInput) error {
	switch {
	case strings.TrimSpace(in.PK) == "":
		return fmt.Errorf("%w: %w: reauthorize needs the service partition", ErrReauthorizeInput, store.ErrInvalidInput)
	case strings.TrimSpace(in.OpID) == "":
		return fmt.Errorf("%w: %w: reauthorize needs the op id", ErrReauthorizeInput, store.ErrInvalidInput)
	case strings.TrimSpace(in.Actor) == "":
		return fmt.Errorf("%w: %w: reauthorize needs who authorizes (actor)", ErrReauthorizeInput, store.ErrInvalidInput)
	case strings.TrimSpace(in.Reason) == "":
		return fmt.Errorf("%w: %w: reauthorize needs a reason; a package is not reauthorized without one", ErrReauthorizeInput, store.ErrInvalidInput)
	}
	return nil
}

// Reauthorize outcomes that are a race or a refusal of the current state, not a
// failure of the system: class conflict.
func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrReauthorizeInput) {
			return telemetry.ClassValidation, true
		}
		if errors.Is(err, ErrReauthorizeConflict) || errors.Is(err, ErrAuthorizationRecorded) ||
			errors.Is(err, ErrLeaseMismatch) || errors.Is(err, ErrNotReauthorizable) {
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}
