package recover

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of `adopt`. Test them with errors.Is / errors.As.
var (
	// ErrAdoptInput: the request is incomplete or malformed (no reason, no actor,
	// no lease, a reason that is too long). Nothing was read or written.
	// Telemetry class: validation.
	ErrAdoptInput = errors.New("recover: invalid adopt request")
	// ErrNotAdoptable: there is nothing to adopt in the state the service is in:
	// the operation is final (FAILED is final: it changed no traffic, a new deploy
	// is a new operation), the service is running a deploy (adopt starts from
	// BLOCKED), the operation has no row (interrupted onboarding: resume), or
	// there is no state at all. Class conflict.
	ErrNotAdoptable = errors.New("recover: nothing to adopt")
	// ErrAdoptBusy: another process holds the service. The concrete error is
	// *AdoptBusyError. Class conflict.
	ErrAdoptBusy = errors.New("recover: the service is held by another process")
	// ErrAdoptLease: the lease the caller holds is not the one in STATE (another
	// owner, a newer epoch) or it was lost. Nothing was written. Class conflict.
	ErrAdoptLease = errors.New("recover: the reservation is not ours")
	// ErrAdoptUnstable: AWS did not give a stable observation (a function is
	// mid-update, failed, or changed between two photos), so it cannot become the
	// baseline. Class conflict.
	ErrAdoptUnstable = errors.New("recover: AWS is not stable enough to adopt")
	// ErrAdoptIncomplete: the observation cannot become a baseline the next deploy
	// can compare against (a function without alias or without the RevisionId of
	// its published configuration, or nothing to observe). Class validation.
	ErrAdoptIncomplete = errors.New("recover: the observation cannot be a baseline")
	// ErrAdoptConflict: the service changed while adopt was closing it (another
	// closer, a takeover). Nothing was applied. Class conditional_failed.
	ErrAdoptConflict = errors.New("recover: the service changed while adopting")
	// errNoDrift: AdoptInput.RequireDrift found AWS equal to the baseline, so there
	// was nothing to adopt. Internal; the public result is AdoptDriftResult.Adopted=false.
	errNoDrift = errors.New("recover: no drift against the baseline")
)

// MaxAdoptActorLen bounds a GitHub login (39) plus the "[bot]" suffix.
const MaxAdoptActorLen = 44

var actorRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,38}(\[bot\])?$`)

// hasVisibleChar reports whether s has at least one letter, number, punctuation
// or symbol: a reason made only of spaces, zero-width or other format characters
// (U+200B...) would sign an adoption with nothing in it.
func hasVisibleChar(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			return true
		}
	}
	return false
}

// MaxAdoptReasonBytes bounds the reason that is stored in the OP and the ADOPT
// step: it is an audit note, not a report.
const MaxAdoptReasonBytes = 512

// ValidateAdoptReason is the single validation of an adopt reason, used by every
// entry point (the adopt command, the deploy --adopt-drift flag, Adopt and
// AdoptDrift). The reason is written into the audit trail, so beyond "not empty,
// at most MaxAdoptReasonBytes, one visible character" it must be one plain line:
// any line break (\n, \r, U+2028, U+2029, U+0085), any other control character
// (category Cc) and any format character (category Cf: bidi overrides, isolates,
// zero-width characters, BOM...) is rejected ANYWHERE in it, including the ends,
// so the raw value (before trimming) must be given. Accents, emoji, CJK and normal
// spaces are accepted. A value that is not valid UTF-8 is rejected first, on the raw value.
func ValidateAdoptReason(reason string) error {
	if !utf8.ValidString(reason) {
		return fmt.Errorf("%w: the reason is not valid UTF-8", ErrAdoptInput)
	}
	trimmed := strings.TrimSpace(reason)
	if trimmed == "" {
		return fmt.Errorf("%w: adopt needs a reason (--reason): an adoption is not signed without one", ErrAdoptInput)
	}
	for _, r := range reason {
		switch {
		case r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029' || r == '\u0085':
			return fmt.Errorf("%w: the reason must be a single line (it has a line break)", ErrAdoptInput)
		case unicode.Is(unicode.Cc, r):
			return fmt.Errorf("%w: the reason has a control character (U+%04X)", ErrAdoptInput, r)
		case unicode.Is(unicode.Cf, r):
			return fmt.Errorf("%w: the reason has an invisible formatting character (U+%04X)", ErrAdoptInput, r)
		}
	}
	if len(trimmed) > MaxAdoptReasonBytes {
		return fmt.Errorf("%w: the reason is longer than %d bytes", ErrAdoptInput, MaxAdoptReasonBytes)
	}
	if !hasVisibleChar(trimmed) {
		return fmt.Errorf("%w: the reason has no visible character (only spaces, invisible or formatting characters)", ErrAdoptInput)
	}
	return nil
}

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrAdoptInput), errors.Is(err, ErrAdoptIncomplete):
			return telemetry.ClassValidation, true
		case errors.Is(err, ErrAdoptConflict):
			return telemetry.ClassConditionalFailed, true
		case errors.Is(err, ErrNotAdoptable), errors.Is(err, ErrAdoptBusy), errors.Is(err, ErrAdoptLease),
			errors.Is(err, ErrAdoptUnstable):
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}

// AdoptBusyError is ErrAdoptBusy with who holds the service. The owner and run
// id are opaque ids, never secrets.
type AdoptBusyError struct {
	OpID, Owner, RunID string
	ExpiresAtMs        int64
}

// Error implements error.
func (e *AdoptBusyError) Error() string {
	return fmt.Sprintf("the service is held by operation %s (owner %s, run %s): adopt starts from a BLOCKED service; wait, or use takeover and resume",
		statusOr(e.OpID, "unknown"), statusOr(e.Owner, "unknown"), statusOr(e.RunID, "unknown"))
}

// Is makes errors.Is(err, ErrAdoptBusy) true.
func (e *AdoptBusyError) Is(target error) bool { return target == ErrAdoptBusy }

// AdoptStore is what adopt needs from the store; *store.Store fits.
type AdoptStore interface {
	TakeoverStore
	AcquireWrite(seen model.State, owner store.Owner, baseGeneration int64, operationID string) (store.Write, *store.Lease, error)
	ResolveRequest(ctx context.Context, pk, hash string, opts ...store.ResolveOption) (store.RequestResolution, error)
}

// AdoptDeps are the collaborators of adopt. Nothing here can change Lambda:
// Observe reads, Baseline writes to S3 and Store writes to DynamoDB.
type AdoptDeps struct {
	Store    AdoptStore
	Baseline baseline.Baseline
	// Observe reads AWS (read-only) for the targets with the live alias of the
	// service (observe.Observe over a LambdaReader, in production).
	Observe func(ctx context.Context, targets []observe.Target) (model.Snapshot, error)
	// PackageFunctions lists the functions of the package an operation was
	// applying (nil: the baseline's functions only). A function the blocked deploy
	// created is in AWS and is not in the baseline: without it the adopted
	// baseline would not know it.
	PackageFunctions func(ctx context.Context, packageRef string) ([]observe.Target, error)
	// Sleep waits between observations; nil waits on a timer that respects ctx.
	Sleep func(ctx context.Context, d time.Duration) error
}

// AdoptInput is one adoption under a lease that the caller holds.
type AdoptInput struct {
	PK, Service, Stage string
	// Alias is the live alias of the service (observe needs it).
	Alias string
	// OpID is the operation the caller means to adopt; empty means "the active
	// one". A final operation (FAILED included) is refused.
	OpID string
	// Actor and Reason sign the adoption (who, why). Both are required.
	Actor, Reason string
	// Lease is the reservation of this process: the fence of every write. It
	// comes from takeover (a BLOCKED service) or from the reservation of a free
	// service (reserveAdoptOp).
	Lease *store.Lease
	// RequireDrift makes adopt a no-op (errNoDrift, nothing written) when AWS
	// matches the baseline: `deploy --adopt-drift` adopts only real drift.
	RequireDrift bool
}

// AdoptResult says what adopt closed.
type AdoptResult struct {
	OperationID string
	// Generation is the new STATE.generation (the previous one + 1).
	Generation int64
	// Baseline is the new baseline (S3 URI and SHA-256 of the observation).
	Baseline baseline.Ref
	// Functions are the keys of the functions the baseline holds, sorted.
	Functions []string
	// Free: there was no blocked operation; adopt opened and closed its own ADOPT
	// operation.
	Free bool
	// Warnings never carry values.
	Warnings []string
}

// Adopt is the logic of `adopt` (SPEC "Adoptar", R5): what AWS holds today
// becomes the new baseline, signed with who and why, and the operation closes
// ADOPTED through the close of S5 (generation+1, new baseline, the lease is
// released in the same transaction).
//
// Rules, in the order they are checked (nothing is written before the last):
//
//  1. Actor and reason are required (reason: at most MaxAdoptReasonBytes). A
//     request without them is ErrAdoptInput and touches nothing, not even a read.
//  2. The lease must be held: Guard-write fresh and equal to STATE's owner and epoch
//     (ErrAdoptLease). Another owner's service is never adopted.
//  3. The active operation must exist (an interrupted onboarding has none: resume)
//     and not be final (FAILED: contract-12, it changed no traffic; a new deploy
//     is a new operation). It must be BLOCKED (a person decides) or the ADOPT
//     operation this process opened for a free service. A running deploy is not
//     adopted (ErrNotAdoptable).
//  4. AWS is observed (read-only) until two consecutive photos are equal and every
//     function is stable; the photo must be complete enough to be compared by the
//     next deploy (alias and RevisionId of the published configuration).
//     Environment variables reach the baseline as keys and RevisionId only
//     (PublishedConfig.Env is never serialized): values are never persisted.
//  5. The baseline is written write-once under generation STATE.generation+1.
//  6. One transaction (CloseWrites + the ADOPT step): STATE AVAILABLE with the new
//     generation and baseline, no lease; OP ADOPTED with adoptActor and adoptReason;
//     step ADOPT (observedRef, actor, reason). All rows or none.
//
// A BLOCKED service stays BLOCKED, and the lease stays ours until it expires, when
// any step before the transaction fails: nothing was applied.
//
// Refused too (ErrAdoptIncomplete): an alias that splits traffic (a gradual stage at 90/10
// adopted would make a future rollback restore that split) and a baseline that
// would be empty (no function exists in AWS any more).
//
// Known limits, documented decisions:
//
//   - The actor is the CI login (GITHUB_TRIGGERING_ACTOR, then GITHUB_ACTOR), checked
//     against the alphabet of GitHub logins. From a laptop with credentials it can be
//     forged: acceptable in CI, which is where the SPEC runs adopt. The SPEC shows a
//     role (role/platform-oncall); this implementation stores the login.
//   - The baseline is written BEFORE the close. Its key is content-addressed
//     (baselines/<service>/<stage>/<generation+1>-<sha256>.json), so if the close fails
//     after the Put the object is harmless garbage: nobody references it, it blocks no
//     later close, and the same content is the same key (idempotent retry).
//   - A service whose baseline cannot be read or has no baselineSha256 is adopted only
//     when the package of the blocked operation names its functions; a free service
//     (no package) in that state cannot be adopted (ErrAdoptIncomplete).
//   - Deviation from K0 contract-6 ("a deploy can carry an adopted drift": adoptActor
//     and adoptReason on the OP of the deploy): `deploy --adopt-drift` adopts in an
//     ADOPT operation of its own, before the deploy's operation exists. Each is its own
//     audit record; the deploy's OP does not carry adoptActor.
func Adopt(ctx context.Context, d AdoptDeps, in AdoptInput) (res AdoptResult, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanAdopt)
	defer telemetry.EndWith(end, &err)()
	return adopt(ctx, d, in)
}

func validateAdopt(d AdoptDeps, in AdoptInput, needLease bool) error {
	if err := ValidateAdoptReason(in.Reason); err != nil {
		return err
	}
	switch {
	case strings.TrimSpace(in.Actor) == "":
		return fmt.Errorf("%w: adopt needs who adopts (the actor of the CI run, GITHUB_ACTOR)", ErrAdoptInput)
	case !actorRE.MatchString(strings.TrimSpace(in.Actor)):
		return fmt.Errorf("%w: the actor is not a GitHub login (letters, digits, '-' and '_', at most %d characters, optional [bot])", ErrAdoptInput, MaxAdoptActorLen)
	case in.PK == "" || in.Service == "" || in.Stage == "" || in.Alias == "":
		return fmt.Errorf("%w: partition, service, stage and alias are required", ErrAdoptInput)
	case needLease && in.Lease == nil:
		return fmt.Errorf("%w: adopt needs the reservation of the service (no lease was given)", ErrAdoptInput)
	case d.Store == nil || d.Baseline == nil || d.Observe == nil:
		return fmt.Errorf("%w: store, baseline and observe are required", ErrAdoptInput)
	}
	return nil
}

func adopt(ctx context.Context, d AdoptDeps, in AdoptInput) (AdoptResult, error) {
	if err := validateAdopt(d, in, true); err != nil {
		return AdoptResult{}, err
	}
	in.Actor, in.Reason = strings.TrimSpace(in.Actor), strings.TrimSpace(in.Reason)
	// Guard (not GuardWrite): adopt READS AWS next, and a read needs a lease that is
	// still valid with margin; an expired or lost lease stops here, before any
	// observation or write.
	if err := in.Lease.Guard(); err != nil {
		return AdoptResult{}, fmt.Errorf("%w: %w", ErrAdoptLease, err)
	}
	state, op, err := adoptTarget(ctx, d.Store, in)
	if err != nil {
		return AdoptResult{}, err
	}
	telemetry.Annotate(ctx, telemetry.RunInfo{
		Command: telemetry.CommandAdopt, OpID: op.SK, OpKind: op.Kind, Direction: op.Direction, BaseGeneration: op.BaseGeneration,
	})

	res := AdoptResult{Free: op.Kind == model.OpKindAdopt}
	base, targets := adoptTargets(ctx, d, in, state, op, &res)
	if len(targets) == 0 {
		return AdoptResult{}, fmt.Errorf("%w: there is no function to observe (no readable baseline and no package)", ErrAdoptIncomplete)
	}
	snap, err := observeStable(ctx, d, targets)
	if err != nil {
		return AdoptResult{}, err
	}
	if in.RequireDrift {
		if base == nil {
			return AdoptResult{}, fmt.Errorf("%w: the baseline of generation %d cannot be read, so drift cannot be judged", ErrAdoptIncomplete, state.Generation)
		}
		if !planner.DetectDrift(base, snap).Drifted() {
			return AdoptResult{}, errNoDrift
		}
	}
	for k, f := range snap.Functions {
		if !f.Exists { // gone from AWS: gone from the baseline (G1's close does the same)
			delete(snap.Functions, k)
		}
	}
	if len(snap.Functions) == 0 {
		return AdoptResult{}, fmt.Errorf("%w: no function of the service exists in AWS: an empty baseline is not adopted", ErrAdoptIncomplete)
	}
	if err := checkBaselineable(snap); err != nil {
		return AdoptResult{}, err
	}
	res.Functions = slices.Collect(maps.Keys(snap.Functions))
	slices.Sort(res.Functions)

	if err := in.Lease.Guard(); err != nil {
		return AdoptResult{}, fmt.Errorf("%w: %w", ErrAdoptLease, err)
	}
	next := state.Generation + 1
	ref, err := d.Baseline.Put(ctx, in.Service, in.Stage, next, snap)
	if err != nil {
		return AdoptResult{}, fmt.Errorf("adopt: write the baseline of generation %d: %w", next, err)
	}
	if err := adoptClose(ctx, d.Store, in, state, op, ref); err != nil {
		return AdoptResult{}, err
	}
	telemetry.UpdateRun(ctx, telemetry.RunInfo{ClosedGeneration: next})
	res.OperationID, res.Generation, res.Baseline = opIDOf(op), next, ref
	return res, nil
}

// adoptTarget reads STATE and the OP under the fence and decides whether this
// operation can be adopted.
func adoptTarget(ctx context.Context, st AdoptStore, in AdoptInput) (model.State, model.Op, error) {
	state, err := st.GetState(ctx, in.PK)
	if errors.Is(err, store.ErrNotFound) {
		return model.State{}, model.Op{}, fmt.Errorf("%w: %s/%s has no recorded state", ErrNotAdoptable, in.Service, in.Stage)
	}
	if err != nil {
		return model.State{}, model.Op{}, fmt.Errorf("adopt: read state: %w", err)
	}
	if state.LeaseOwner != in.Lease.Owner || state.LeaseEpoch != in.Lease.Epoch {
		return model.State{}, model.Op{}, fmt.Errorf("%w: STATE has %q/%d, this process holds %q/%d",
			ErrAdoptLease, state.LeaseOwner, state.LeaseEpoch, in.Lease.Owner, in.Lease.Epoch)
	}
	if in.OpID != "" && in.OpID != state.ActiveOperationID {
		if err := refuseFinalOp(ctx, st, in, in.OpID); err != nil {
			return model.State{}, model.Op{}, err
		}
		return model.State{}, model.Op{}, fmt.Errorf("%w: %s is not the operation that holds the service (%s)", ErrNotAdoptable, in.OpID, statusOr(state.ActiveOperationID, "none"))
	}
	if state.ActiveOperationID == "" {
		return model.State{}, model.Op{}, fmt.Errorf("%w: %s/%s has no active operation", ErrNotAdoptable, in.Service, in.Stage)
	}
	op, err := st.GetOp(ctx, in.PK, state.ActiveOperationID)
	if errors.Is(err, store.ErrNotFound) {
		return model.State{}, model.Op{}, fmt.Errorf("%w: operation %s has no row (an interrupted onboarding?): use `draft-deploy resume`", ErrNotAdoptable, state.ActiveOperationID)
	}
	if err != nil {
		return model.State{}, model.Op{}, fmt.Errorf("adopt: read operation %s: %w", state.ActiveOperationID, err)
	}
	if op.Status.IsFinal() {
		return model.State{}, model.Op{}, finalOpError(state.ActiveOperationID, op.Status)
	}
	blocked := op.Status == model.OpBlocked && state.Availability == model.AvailabilityBlocked
	own := op.Kind == model.OpKindAdopt && op.Status == model.OpRunning && state.Availability == model.AvailabilityBusy
	if !blocked && !own {
		return model.State{}, model.Op{}, fmt.Errorf("%w: operation %s is %s and the service is %s: adopt starts from BLOCKED", ErrNotAdoptable, state.ActiveOperationID, op.Status, state.Availability)
	}
	if op.BaseGeneration != state.Generation {
		return model.State{}, model.Op{}, fmt.Errorf("%w: operation %s was based on generation %d and the service is at %d", ErrAdoptConflict, state.ActiveOperationID, op.BaseGeneration, state.Generation)
	}
	op.SK = model.OpSK(state.ActiveOperationID)
	return state, op, nil
}

func finalOpError(opID string, st model.OpStatus) error {
	if st == model.OpFailed {
		return fmt.Errorf("%w: operation %s is FAILED: it changed no traffic and there is nothing to adopt; a new deploy is a new operation", ErrNotAdoptable, opID)
	}
	return fmt.Errorf("%w: operation %s is already %s", ErrNotAdoptable, opID, st)
}

// refuseFinalOp returns the refusal for an explicitly named operation that is
// final, or nil when it is not (or cannot be read: the caller refuses anyway).
func refuseFinalOp(ctx context.Context, st AdoptStore, in AdoptInput, opID string) error {
	op, err := st.GetOp(ctx, in.PK, opID)
	if err != nil {
		return nil
	}
	if op.Status.IsFinal() {
		return finalOpError(opID, op.Status)
	}
	return nil
}

// adoptTargets reads the baseline of the current generation (to know which
// functions to look at) and the functions of the package the blocked operation
// was applying. Both are best effort: the observation, not the baseline, is what
// becomes the new baseline.
func adoptTargets(ctx context.Context, d AdoptDeps, in AdoptInput, state model.State, op model.Op, res *AdoptResult) (*model.Snapshot, []observe.Target) {
	seen := map[string]observe.Target{}
	var base *model.Snapshot
	switch {
	case state.BaselineSHA256 == "" || state.BaselineRef == "":
		res.Warnings = append(res.Warnings, "the service has no verified baseline hash: its functions are not read from it")
	default:
		doc, err := d.Baseline.Get(ctx, in.Service, in.Stage, baseline.Ref{URI: state.BaselineRef, SHA256: state.BaselineSHA256})
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("the baseline of generation %d cannot be read (%s)", state.Generation, telemetry.ClassifyError(err)))
			break
		}
		base = &doc.Snapshot
		for k, f := range doc.Snapshot.Functions {
			if f.Name != "" {
				seen[k] = observe.Target{Key: k, Name: f.Name}
			}
		}
	}
	if op.PackageRef != "" && d.PackageFunctions != nil {
		fns, err := d.PackageFunctions(ctx, op.PackageRef)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("the package of the operation cannot be read (%s): a function it created is not recorded", telemetry.ClassifyError(err)))
		}
		for _, t := range fns {
			seen[t.Key] = t
		}
	}
	out := make([]observe.Target, 0, len(seen))
	for _, k := range slices.Sorted(maps.Keys(seen)) {
		out = append(out, seen[k])
	}
	return base, out
}

// adoptClose is step 6: the ADOPT step and the close of S5 in one transaction,
// retried only when the result is unknown (S1 recognises our own write).
func adoptClose(ctx context.Context, st AdoptStore, in AdoptInput, state model.State, op model.Op, ref baseline.Ref) (err error) {
	opID := opIDOf(op)
	steps, err := st.ListSteps(ctx, in.PK, opID)
	if err != nil {
		return fmt.Errorf("adopt: list steps of %s: %w", opID, err)
	}
	ws, err := store.CloseWrites(store.CloseInput{
		PK: in.PK, OpID: opID, OpRevision: op.Revision, Fence: in.Lease.Fence(), BaseGeneration: state.Generation,
		Baseline: ref, Direction: op.Direction, FromStatus: op.Status, FinalStatus: model.OpAdopted,
		ClosedAt: time.Now(), OpChanges: []store.Change{store.Set("adoptActor", in.Actor), store.Set("adoptReason", in.Reason)},
	})
	if err != nil {
		return fmt.Errorf("adopt: build the close: %w", err)
	}
	ws = append(ws, store.Create(model.Step{
		Key:  model.Key{PK: in.PK, SK: model.StepSK(opID, nextStepSeq(steps))},
		Kind: model.StepAdopt, Status: model.StepConfirmed,
		ExecutionID: strings.TrimPrefix(in.Lease.Owner, in.Lease.RunID+"/"), LeaseEpoch: in.Lease.Epoch,
		ObservedRef: ref.URI, Actor: in.Actor, Reason: in.Reason,
	}))
	ctx, end := telemetry.Start(ctx, telemetry.SpanClose)
	defer telemetry.EndWith(end, &err)()
	if err := in.Lease.GuardWrite(); err != nil {
		return fmt.Errorf("%w: %w", ErrAdoptLease, err)
	}
	var info store.WriteInfo
	for range maxAdoptUnknownTries {
		if info, err = st.TransactInfo(ctx, ws...); !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	telemetry.Annotate(ctx, telemetry.DBInfo{
		OwnWrite: info.OwnReplay, TransactionItems: int64(info.Items),
		ConditionFailed: errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) || info.OwnReplay,
	})
	if err != nil {
		if errors.Is(err, store.ErrTransactionCanceled) || errors.Is(err, store.ErrConditionFailed) {
			return fmt.Errorf("%w: operation %s of %s/%s: %w", ErrAdoptConflict, opID, in.Service, in.Stage, err)
		}
		return fmt.Errorf("adopt: close operation %s: %w", opID, err)
	}
	return nil
}

// maxAdoptUnknownTries bounds the resend of a write whose answer was lost.
const maxAdoptUnknownTries = 3

// opIDOf is the operation id of an OP row.
func opIDOf(op model.Op) string { return strings.TrimPrefix(op.SK, "OP#") }

// ValidAdoptActor reports whether actor is acceptable as who signs an adoption: a
// GitHub login (optionally a [bot]).
func ValidAdoptActor(actor string) bool { return actorRE.MatchString(strings.TrimSpace(actor)) }
