package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// ErrCloseTooLarge: the close needs more operations than one DynamoDB
// transaction takes (MaxTransactItems). The concrete error is *CloseTooLargeError.
//
// The way out, deliberately not implemented here (G1 does it if a service ever
// needs it): close in two phases. Phase 1 writes the FUNCTION rows in
// transactions of their own while the lease is still held (they are conditional
// on revision, so a replay is recognised) and phase 2 is the close below with
// no FUNCTION rows. Phase 2 stays the single atomic step that makes the deploy
// "the last good state"; phase 1 never changes STATE. FUNCTION rows are optional
// at close (the SPEC's close writes only STATE and OP), so most services never
// need this.
var ErrCloseTooLarge = errors.New("store: close does not fit in one transaction")

// CloseTooLargeError carries the number of operations the close needs.
type CloseTooLargeError struct {
	Operations int // STATE + OP + one per FUNCTION row
	Max        int // MaxTransactItems
}

// Error implements error.
func (e *CloseTooLargeError) Error() string {
	return fmt.Sprintf("store: close needs %d operations in one transaction, the limit is %d (close the FUNCTION rows in a first phase)", e.Operations, e.Max)
}

// Is makes errors.Is match ErrCloseTooLarge.
func (e *CloseTooLargeError) Is(target error) bool { return target == ErrCloseTooLarge }

// CloseFunction is a FUNCTION row of the op that the close writes in the same
// transaction (final classification), under its expected revision.
type CloseFunction struct {
	Name           string
	Revision       int64
	Classification model.Classification
}

// CloseInput describes the close of one operation. The baseline must already be
// in S3 (the caller puts it with baseline.Put for generation BaseGeneration+1
// BEFORE closing); the close only references it.
//
// contract-13: the baseline key is content-addressed
// (baselines/<service>/<stage>/<generation>-<sha256>.json). The close stores the
// EXACT key (STATE.baselineRef = Baseline.URI) and the hash (STATE.baselineSha256
// = Baseline.SHA256) in the same transaction, and refuses a Ref whose key is not
// of this service and stage, whose generation is not BaseGeneration+1 or whose
// hash is not Baseline.SHA256. Every reader takes the key from STATE.
type CloseInput struct {
	PK   string
	OpID string
	// OpRevision is the revision of the OP row the caller read.
	OpRevision int64
	// Fence is the lease the caller holds (owner and epoch).
	Fence Fence
	// BaseGeneration is STATE.generation the caller saw (OP.baseGeneration). The
	// close applies only if it is still the current one: nobody closed in
	// between (CH-04.2). The new generation is BaseGeneration+1.
	BaseGeneration int64
	// Baseline is the Ref that baseline.Put returned for the new generation
	// (BaseGeneration+1): its URI is the exact key, its SHA256 the content hash.
	Baseline baseline.Ref
	// Direction is the OP's direction: FORWARD closes RUNNING as SUCCEEDED,
	// ROLLBACK closes ROLLING_BACK as ROLLED_BACK. A rollback closes with the
	// same mechanism and also bumps generation and writes the new baseline (the
	// state after the rollback is a new last good state: SPEC, Revertir).
	Direction model.Direction
	// FromStatus and FinalStatus override the defaults of Direction, for the
	// other closers (adopt: BLOCKED to ADOPTED). FinalStatus must be final.
	FromStatus  model.OpStatus
	FinalStatus model.OpStatus
	// ClosedAt is when the close happens. The caller fixes it ONCE, before any retry: a retry after a lost response recognises
	// its own write by the values it holds, so a clock read inside the close would never match. Zero writes no closedAt.
	ClosedAt time.Time
	// Functions are optional FUNCTION rows to write in the same transaction.
	// Normally leave it empty: the SPEC's close writes only STATE and OP, and
	// every row adds an operation and brings the limit of 100 closer.
	Functions []CloseFunction
	// OpChanges are extra changes for the OP row (adopt: adoptActor,
	// adoptReason). They may not touch status, phase, closedGeneration,
	// revision, direction or baseGeneration: the close owns them.
	OpChanges []Change
}

// CloseWrites returns the writes of the close, for a caller that runs them inside
// its own Transact (S6, R4, R5). Order: STATE, OP, FUNCTION rows. It returns
// ErrInvalidInput for bad input and *CloseTooLargeError (ErrCloseTooLarge) when
// they do not fit in one transaction.
//
//  1. STATE, fenced by (Owner, Epoch): generation = base+1 with Set and the
//     computed value; baselineRef (the exact key) and baselineSha256 from the Ref; availability
//     AVAILABLE; leaseOwner, activeOperationId, leaseExpiresAt and leaseRunId
//     removed (leaseEpoch is kept). Conditions: generation = BaseGeneration and
//     activeOperationId = OpID. The close releases the lease, so it changes the
//     lease identity, and S1's own-write criterion applies as for any STATE
//     write: the row must hold the identity the write leaves (owner empty, same
//     epoch) AND every Set value (generation = base+1, baselineRef,
//     baselineSha256, availability) AND have every Remove absent. A retry after
//     a lost response therefore succeeds only when this very close was applied;
//     another closer's baseline, or a release without close, is not ours. Incr is
//     not used for generation: it cannot be verified on replay.
//  2. OP, revision OpRevision: status final, phase DONE, closedGeneration =
//     base+1 (Set), only if direction, status and baseGeneration are still what
//     the caller saw. The OP is written only if the lease is still ours because
//     the fence is a condition of write 1 in the same transaction (a Check on
//     STATE would be a second write to the same item, which Transact refuses).
//  3. Each FUNCTION: classification Set, under its expected revision.
func CloseWrites(in CloseInput) ([]Write, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	if n := 2 + len(in.Functions); n > MaxTransactItems {
		return nil, &CloseTooLargeError{Operations: n, Max: MaxTransactItems}
	}
	from, final := in.statuses()
	next := in.BaseGeneration + 1
	opKey := model.Key{PK: in.PK, SK: model.OpSK(in.OpID)}

	state := UpdateState(in.PK, in.Fence, closeStateChanges(in, next), Eq("generation", in.BaseGeneration), Eq("activeOperationId", in.OpID))

	opChanges := append([]Change{
		Set("status", final),
		Set("phase", model.PhaseDone),
		Set("closedGeneration", next),
		Set("baselineRef", in.Baseline.URI), // contract-16: where the baseline of this generation is
		Set("baselineSha256", in.Baseline.SHA256),
	}, in.OpChanges...)
	if !in.ClosedAt.IsZero() {
		opChanges = append(opChanges, Set("closedAt", in.ClosedAt.UnixMilli()))
	}
	op := UpdateRow(opKey, in.OpRevision, opChanges,
		Eq("direction", in.Direction), Eq("status", from), Eq("baseGeneration", in.BaseGeneration))

	ws := []Write{state, op}
	for _, f := range in.Functions {
		ws = append(ws, UpdateRow(model.Key{PK: in.PK, SK: model.FunctionSK(in.OpID, f.Name)}, f.Revision,
			[]Change{Set("classification", f.Classification)}))
	}
	return ws, nil
}

// Close closes the operation in one transaction (all or nothing). It does not
// upload the baseline: the caller did, with baseline.Put, and passes the Ref.
//
// Results: nil when the close was applied, or was already applied by this same
// close (a retry after a lost response: the rows hold this close's values);
// *TransactionCanceledError (ErrTransactionCanceled) with a reason per operation
// and nothing written when the generation moved, the lease is not ours any more
// (old epoch), a row has another revision, or another process closed;
// *CloseTooLargeError; ErrInvalidInput; or a wrapped transient error to retry.
// The call is the span recovery.close (db.* attributes; own_write_recognized
// when the retry is recognised as ours).
//
// One case is not a replay: if our close was applied and then someone acquired
// the lease again, a retry sees a newer epoch and fails. The caller then reads
// the OP (status final, closedGeneration = base+1) to know it was closed.
func (s *Store) Close(ctx context.Context, in CloseInput) (err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanClose)
	defer telemetry.EndWith(end, &err)()
	ws, err := CloseWrites(in)
	if err != nil {
		return err
	}
	info, err := s.TransactInfo(ctx, ws...)
	var tce *TransactionCanceledError
	telemetry.Annotate(ctx, telemetry.DBInfo{
		OwnWrite:         info.OwnReplay,
		TransactionItems: int64(info.Items),
		ConditionFailed:  errors.As(err, &tce) || info.OwnReplay, // lost race or own write (DBInfo)
	})
	return err
}

// closeStateChanges are the STATE changes of the close. They are the release of
// S2's Lease.ReleaseWrite(extra...) (Remove leaseOwner, leaseExpiresAt,
// leaseRunId and activeOperationId; Set availability = AVAILABLE; leaseEpoch
// untouched, so it is kept) with the extras generation = base+1, baselineRef and
// baselineSha256, and the conditions generation = base and activeOperationId =
// op on top of the fence. It is spelled out here, in the same order, so S5 does
// not depend on S2's branch; TestCloseStateWriteMatchesLeaseReleaseWrite keeps
// the two equal.
func closeStateChanges(in CloseInput, next int64) []Change {
	return []Change{
		Remove("leaseOwner"),
		Remove("leaseExpiresAt"),
		Remove("leaseRunId"),
		Remove("activeOperationId"),
		Set("availability", model.AvailabilityAvailable),
		Set("generation", next),
		Set("baselineRef", in.Baseline.URI),
		Set("baselineSha256", in.Baseline.SHA256),
	}
}

func (in CloseInput) statuses() (from, final model.OpStatus) {
	from, final = in.FromStatus, in.FinalStatus
	switch in.Direction {
	case model.DirectionForward:
		from, final = orStatus(from, model.OpRunning), orStatus(final, model.OpSucceeded)
	case model.DirectionRollback:
		from, final = orStatus(from, model.OpRollingBack), orStatus(final, model.OpRolledBack)
	}
	return from, final
}

func orStatus(v, def model.OpStatus) model.OpStatus {
	if v == "" {
		return def
	}
	return v
}

// ValidateBaselineRef pins a baseline Ref to a service partition and a
// generation: it must be a content-addressed key of THIS service and stage (the
// last two fields of pk, compared exactly), of generation wantGeneration, with a
// key hash equal to ref.SHA256. A legacy "<generation>.json" key, a key without
// hash, or one built from the generation alone is refused. Every writer of
// STATE.baselineRef uses it: Close/CloseWrites (wantGeneration = BaseGeneration+1)
// and the onboarding close (wantGeneration = model.OnboardGeneration).
func ValidateBaselineRef(pk string, ref baseline.Ref, wantGeneration int64) error {
	loc, err := baseline.ParseURI(ref.URI)
	if err != nil {
		return fmt.Errorf("baseline Ref: %w", err)
	}
	parts := strings.Split(pk, "#")
	if len(parts) != 5 || parts[3] != loc.Service || parts[4] != loc.Stage {
		return fmt.Errorf("baseline Ref %q is not of this service and stage (%s)", ref.URI, pk)
	}
	if loc.Generation != wantGeneration {
		return fmt.Errorf("baseline Ref %q is generation %d, expected %d", ref.URI, loc.Generation, wantGeneration)
	}
	if loc.SHA256 != ref.SHA256 {
		return fmt.Errorf("baseline Ref %q: the key hash and Baseline.SHA256 differ", ref.URI)
	}
	return nil
}

func (in CloseInput) validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: close: %s", ErrInvalidInput, fmt.Sprintf(format, a...))
	}
	switch {
	case in.PK == "" || in.OpID == "":
		return bad("PK and OpID are required")
	case in.Fence.Owner == "" || in.Fence.Epoch < 1:
		return bad("the fence needs the owner and epoch of the lease being released")
	case in.BaseGeneration < 0 || in.OpRevision < 0:
		return bad("negative generation or revision")
	case in.Baseline.URI == "" || in.Baseline.SHA256 == "":
		return bad("the baseline Ref needs URI and SHA256 (put it before closing)")
	}
	if err := ValidateBaselineRef(in.PK, in.Baseline, in.BaseGeneration+1); err != nil {
		return bad("%v", err)
	}
	if in.Direction != model.DirectionForward && in.Direction != model.DirectionRollback {
		return bad("direction %q is not FORWARD or ROLLBACK", in.Direction)
	}
	_, final := in.statuses()
	if !final.IsFinal() {
		return bad("status %q is not final", final)
	}
	if final == model.OpFailed {
		// FAILED raises no generation and has no baseline: only CloseFailed writes it.
		return bad("status FAILED is written by CloseFailed, never by Close")
	}
	for _, ch := range in.OpChanges {
		switch ch.attr {
		case "status", "phase", "closedGeneration", "closedAt", "revision", "direction", "baseGeneration", "baselineRef", "baselineSha256":
			return bad("OpChanges cannot change %q: the close owns it", ch.attr)
		}
	}
	for _, f := range in.Functions {
		if f.Name == "" || f.Classification == "" {
			return bad("every FUNCTION needs a name and a classification")
		}
	}
	return nil
}
