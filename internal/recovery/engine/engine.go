// Package engine runs steps and verifies unknown ones against AWS.
//
// # The step (X1)
//
// Every call that changes AWS goes through Engine.Run, which records it in the
// ledger (the STEP rows) around the call:
//
//	before_intent   write INTENT   after_intent   Guard + call   after_call   before_confirm   write the result
//
// The four phases are the four points at which internal/recovery/fault can cut
// the process (fault.Cut). Cutting at any of them leaves the ledger consistent:
//
//   - before_intent: nothing written, AWS not called (no step exists).
//   - after_intent: step INTENT, AWS not called.
//   - after_call and before_confirm: step INTENT, AWS applied the change. The
//     next process finds the INTENT, refuses to advance (Run returns
//     ErrPreviousNotConfirmed) and Resolve reads AWS to close it.
//
// A step never starts without the previous one CONFIRMED. A FAILED previous
// step also blocks, unless the caller says (Spec.AfterFailed) that this step is
// the decision taken after the failure: a rollback step, or the retry of a step
// that verify found not applied. Only FAILED is skipped: INTENT and UNKNOWN
// always block, whatever the flag says. The engine does not know the direction
// of the operation, so it cannot tell a rollback step from a forward one: the
// callers (R2, R3, R4, G1) must set AfterFailed only on rollback steps or on the
// explicit retry of a step verify found not applied. A closed step is never
// modified: the retry of a FAILED step is a new step. The one other exception is
// AllowAfterFailed (see there): resume only, first step only, no-effect kinds only.
//
// TAKEOVER rows (written by R2 CONFIRMED after the step a dead process left open)
// are not steps for the engine: Last, the gate and Resolve skip them, so an open
// INTENT behind a TAKEOVER still blocks Run and is still what Resolve closes. The
// next step number does follow the TAKEOVER row.
//
// Each step row records the function it is about (STEP.function, contract-14), from
// Spec.Function, so a reader can tell which function an open step belongs to even
// when two functions share the same Desired.
//
// # Results
//
//   - The call answers: CONFIRMED.
//   - Throttling or a conflict (function busy): wait (exponential backoff with
//     jitter, injected clock) and call again, up to Policy.MaxAttempts; when they
//     run out the error wraps ErrRetriesExhausted. Same for a 412 (stale
//     RevisionId), which is never retried with the same RevisionId. This
//     "rejected" is only a premise, "so nothing was applied", that holds if the AWS
//     client does not retry inside: an internal attempt may apply the change and
//     the next one get the conflict or the throttle. So, with Spec.Verify the
//     engine reads AWS (after Guard) before closing: applied is CONFIRMED, not
//     applied is FAILED (ErrNotApplied), a failed read leaves the step INTENT
//     (never FAILED blind). Without Verify the step is FAILED on the premise; the
//     clients that mutate should then be built with a retry limit of 1.
//     ErrWriteRetriesExhausted is the other case: a DynamoDB write of the ledger
//     ran out of attempts and the step stays as it was.
//   - A definite rejection (validation, permission, not found, a failed
//     condition): FAILED.
//   - Anything ambiguous (timeout, 5xx, a cut connection, an error nobody can
//     classify): UNKNOWN. If Spec.Verify is given the engine reads AWS right away
//     (X2 supplies it): applied is CONFIRMED, not applied is FAILED (ErrNotApplied)
//     and a failed read leaves the step UNKNOWN. Without Verify the step stays
//     UNKNOWN and Run returns *UnknownError (class lost_response).
//   - The context is canceled during the call, or the lease guard refuses: the
//     step stays INTENT (a closing write would not be safe to attempt); resume
//     resolves it.
//
// # Rule 5 (lease before AWS)
//
// Lease.Guard runs immediately before every call to AWS, with no I/O in between
// (the DynamoDB writes come before it or after the call). Lease.GuardWrite is
// not used here: the lease's Transact runs it for DynamoDB writes, and it does
// NOT mean a current lease.
//
// DynamoDB writes (INTENT, UNKNOWN, CONFIRMED, FAILED) retry with the same
// policy on throttling, conflict and lost responses; the store's own-write rule
// makes resending the same Write safe. A lost lease is final and is never
// retried.
//
// # Telemetry
//
// One recovery.step span per Run/Resolve with recovery.step.intent, .wait,
// .verify and .confirm children; see docs/recovery/CONTRACTS.md.
package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Lease is what the engine needs from *store.Lease.
type Lease interface {
	// Guard is rule 5: the lease is current with at least 30 s left.
	Guard() error
	// TransactInfo writes under the lease fence.
	TransactInfo(ctx context.Context, ws ...store.Write) (store.WriteInfo, error)
	// Fence carries the lease epoch, recorded in every step.
	Fence() store.Fence
}

// StepReader lists the steps of an operation (*store.Store).
type StepReader interface {
	ListSteps(ctx context.Context, pk, opID string) ([]model.Step, error)
}

// Config configures New.
type Config struct {
	PK          string // partition of the service (model.PartitionKey)
	OpID        string
	ExecutionID string // STEP.executionId: which process did the step
	Lease       Lease
	Steps       StepReader
	Clock       Clock  // default RealClock
	Retry       Policy // zero value: the defaults
	// Resume says this engine belongs to a resumed operation (R3). Only such an engine honors AllowAfterFailed.
	Resume bool
}

// Engine records and runs the steps of ONE operation. Steps run one at a time
// (Run and Resolve are serialized); a second process on the same operation is
// stopped by the lease fence and by the step's Create condition.
type Engine struct {
	cfg  Config
	mu   sync.Mutex
	last *model.Step // last step of the ledger, with the revision this process knows
	next int64
	ran  bool // a step was already run by this engine (AllowAfterFailed is for the first one only)
}

// New builds the engine of an operation and reads its ledger (consistently), so
// a resumed operation knows where it stands.
func New(ctx context.Context, cfg Config) (*Engine, error) {
	switch {
	case cfg.PK == "" || cfg.OpID == "":
		return nil, fmt.Errorf("%w: partition key and operation id are required", ErrInvalidSpec)
	case cfg.Lease == nil || cfg.Steps == nil:
		return nil, fmt.Errorf("%w: a lease and a step reader are required", ErrInvalidSpec)
	}
	if cfg.Clock == nil {
		cfg.Clock = RealClock{}
	}
	steps, err := cfg.Steps.ListSteps(ctx, cfg.PK, cfg.OpID)
	if err != nil {
		return nil, fmt.Errorf("engine: read the ledger: %w", err)
	}
	e := &Engine{cfg: cfg, next: 1}
	if n := len(steps); n > 0 {
		// The next number follows the very last row, TAKEOVER included: R2 writes
		// its row at the next number and nothing may reuse it.
		seq, err := e.seqOf(steps[n-1])
		if err != nil {
			return nil, err
		}
		e.next = seq + 1
		// But the last STEP of the ledger, the one the gate and Resolve look at,
		// ignores TAKEOVER rows (see isLedgerStep).
		for i := n - 1; i >= 0; i-- {
			if isLedgerStep(steps[i]) {
				last := steps[i]
				e.last = &last
				break
			}
		}
	}
	return e, nil
}

// isLedgerStep says whether a row is a step the engine runs and gates on. A
// TAKEOVER row is written by R2 (recover.Takeover) CONFIRMED, after whatever step
// the dead process left, INTENT or UNKNOWN included: it records who took the turn,
// it does not close that step. Taking it as the last step would hide the open one
// (Last, the gate and Resolve would all see "CONFIRMED") and let Run start a new
// step with the INTENT still open.
func isLedgerStep(s model.Step) bool { return s.Kind != model.StepTakeover }

func (e *Engine) seqOf(s model.Step) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimPrefix(s.SK, model.StepPrefix(e.cfg.OpID)), 10, 64)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%w: step row %q has no step number", ErrInvalidSpec, s.SK)
	}
	return n, nil
}

// Next is the number the next step will get.
func (e *Engine) Next() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.next
}

// Last returns the last step of the ledger as this process knows it. TAKEOVER
// rows are not steps for this purpose: they are skipped.
func (e *Engine) Last() (model.Step, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.last == nil {
		return model.Step{}, false
	}
	return *e.last, true
}

// VerifyFunc reads AWS and says whether the change of the step is there. result
// is stored in STEP.result when it is applied. A returned error means "could not
// find out": the step is left as it was. X2 provides the real ones.
type VerifyFunc func(ctx context.Context) (applied bool, result string, err error)

// Spec describes one step.
type Spec struct {
	Kind model.StepKind
	// Function is the plain name of the function the step is about (no ARN, no
	// name:alias, no path: Run refuses it); empty for a global step (ENSURE_IAM,
	// RECONCILE_HTTP_API) and allowed empty for some kinds; required for
	// CREATE_FUNCTION, UPDATE_CODE, UPDATE_PUBLISHED_CONFIG, PUBLISH_VERSION and
	// DELETE_FUNCTION. The engine stores it in STEP.function (contract-14) and in
	// the span.
	Function string
	// Desired is what AWS is asked, canonical JSON (CONTRACTS, Conventions).
	Desired string
	// Call performs the AWS call. The engine runs Lease.Guard right before it, on
	// every attempt. It must be safe to repeat after a throttling or conflict
	// error (nothing was applied). ctx carries the recovery.step span: the
	// step type adds its lambda.* attributes with telemetry.Annotate(ctx, ...) and
	// wraps its poll loop with StartWait. The returned result is stored in
	// STEP.result (what a validation measured).
	Call func(ctx context.Context) (result string, err error)
	// Verify is optional: reads AWS to resolve an UNKNOWN step on the spot.
	Verify VerifyFunc
	// AfterFailed lets the step start although the previous one is FAILED.
	AfterFailed bool
}

// Result is how a step ended.
type Result struct {
	Seq            int64
	Status         model.StepStatus
	Result         string
	Attempts       int // AWS calls made
	RetryCount     int // retries of AWS calls and of DynamoDB writes
	ThrottledCount int
	Backoff        int64 // milliseconds waited between retries
	AlreadyApplied bool  // verify found the change done
}

func (s Spec) validate() error {
	if s.Kind == "" || s.Call == nil {
		return fmt.Errorf("%w: a step needs a kind and a call", ErrInvalidSpec)
	}
	// STEP.function is the plain function name (contract-14): an ARN or a
	// name:alias would be stored and compared as if it were a name.
	if strings.ContainsAny(s.Function, ":/") {
		return fmt.Errorf("%w: Function must be a plain function name, not an ARN, a qualified name or a path", ErrInvalidSpec)
	}
	if s.Function == "" && needsFunction(s.Kind) {
		return fmt.Errorf("%w: a %s step needs the function it is about (Spec.Function)", ErrInvalidSpec, s.Kind)
	}
	return nil
}

// needsFunction: the kinds where a step is about exactly one function, so an
// empty STEP.function could only be a mistake. The others (UPDATE_ALIAS,
// UPDATE_UNPUBLISHED_FIELD, PREFLIGHT, VALIDATE_*, SYNC_TRIGGERS) may leave it
// empty without ambiguity for the reader, and the global ones (ENSURE_IAM,
// RECONCILE_HTTP_API) always do.
func needsFunction(k model.StepKind) bool {
	switch k {
	case model.StepCreateFunction, model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion, model.StepDeleteFunction:
		return true
	}
	return false
}

// stepState is what one Run accumulates.
type stepState struct {
	e       *Engine
	seq     int64
	res     Result
	waitMS  int64
	polls   int64
	sctx    context.Context // recovery.step span, for events
	started bool
}

func (st *stepState) telemetryResult() telemetry.StepResult {
	return telemetry.StepResult{
		Status:         st.res.Status,
		Attempts:       int64(st.res.Attempts),
		RetryCount:     int64(st.res.RetryCount),
		RetryBackoffMS: st.res.Backoff,
		ThrottledCount: int64(st.res.ThrottledCount),
		AlreadyApplied: st.res.AlreadyApplied,
		WaitMS:         st.waitMS,
		WaitPolls:      st.polls,
	}
}

type stateKey struct{}

// StartWait opens recovery.step.wait for a step type's poll loop (the code of
// steps/* that waits until Lambda finishes updating). Call the returned function
// when the wait ends with the polls made and the error, if any. The time and the
// polls are added to step.wait_ms and step.wait.polls of the step. Outside a step
// it only opens the span.
func StartWait(ctx context.Context) (context.Context, func(polls int64, err error)) {
	wctx, end := telemetry.Phase(ctx, telemetry.PhaseWait)
	st, _ := ctx.Value(stateKey{}).(*stepState)
	if st == nil {
		return wctx, func(_ int64, err error) { end(err) }
	}
	start := st.e.cfg.Clock.Now()
	return wctx, func(polls int64, err error) {
		st.waitMS += st.e.cfg.Clock.Now().Sub(start).Milliseconds()
		st.polls += polls
		end(err)
	}
}

// Run executes one step (see the package documentation).
func (e *Engine) Run(ctx context.Context, spec Spec) (res Result, err error) {
	if err := spec.validate(); err != nil {
		return Result{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	afterFailed, err := e.retryPermit(ctx, spec)
	if err != nil {
		return Result{}, err
	}
	if err := e.gate(spec.AfterFailed || afterFailed); err != nil {
		return Result{}, err
	}
	e.ran = true
	seq := e.next
	st := &stepState{e: e, seq: seq, res: Result{Seq: seq}}
	sctx, end := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: seq, Kind: spec.Kind, Function: spec.Function})
	defer telemetry.EndWith(end, &err)()
	sctx = context.WithValue(sctx, stateKey{}, st)
	st.sctx = sctx
	defer func() {
		res = st.res
		if st.started {
			telemetry.Annotate(sctx, st.telemetryResult())
		}
	}()

	if err = fault.Cut(strconv.FormatInt(seq, 10), fault.BeforeIntent); err != nil {
		return res, err
	}
	row := model.Step{
		Key:         model.Key{PK: e.cfg.PK, SK: model.StepSK(e.cfg.OpID, seq)},
		Kind:        spec.Kind,
		Status:      model.StepIntent,
		Desired:     spec.Desired,
		Function:    spec.Function,
		ExecutionID: e.cfg.ExecutionID,
		LeaseEpoch:  e.cfg.Lease.Fence().Epoch,
	}
	if err = e.persist(sctx, st, telemetry.PhaseIntent, store.Create(row)); err != nil {
		return res, err
	}
	e.last, e.next = &row, seq+1
	st.res.Status, st.started = model.StepIntent, true

	if err = fault.Cut(strconv.FormatInt(seq, 10), fault.AfterIntent); err != nil {
		return res, err
	}

	result, callErr := e.call(sctx, st, spec)
	var ge *guardError
	switch {
	case callErr != nil && asGuard(callErr, &ge):
		return res, ge.err // AWS not called by this attempt; the step stays INTENT
	case callErr != nil && ctx.Err() != nil:
		return res, callErr // canceled mid-call: no safe write, resume resolves it
	}
	if err = fault.Cut(strconv.FormatInt(seq, 10), fault.AfterCall); err != nil {
		return res, err
	}
	if err = fault.Cut(strconv.FormatInt(seq, 10), fault.BeforeConfirm); err != nil {
		return res, err
	}

	switch outcomeOf(callErr) {
	case outcomeConfirmed:
		return res, e.close(sctx, st, model.StepConfirmed, result)
	case outcomeFailed:
		if spec.Verify != nil && maybeApplied(callErr) {
			// "Rejected" is not proof that nothing was applied: read AWS first.
			return res, e.verify(sctx, st, spec.Verify, callErr)
		}
		if err = e.close(sctx, st, model.StepFailed, ""); err != nil {
			return res, err
		}
		return res, &StepFailedError{Seq: seq, Err: callErr}
	}
	// Ambiguous: record UNKNOWN, then read AWS if we can.
	if err = e.close(sctx, st, model.StepUnknown, ""); err != nil {
		return res, err
	}
	if spec.Verify == nil {
		return res, &UnknownError{Seq: seq, Err: callErr}
	}
	return res, e.verify(sctx, st, spec.Verify, callErr)
}

// ResolveSpec resolves the pending step of a resumed operation.
type ResolveSpec struct {
	Function string // telemetry only; empty: the function stored in the step row
	Verify   VerifyFunc
}

// Resolve closes the last step of the ledger when it is INTENT or UNKNOWN (a cut
// process left it so): it reads AWS (ResolveSpec.Verify) and closes it CONFIRMED
// if the change is there or FAILED (ErrNotApplied) if it is not. When the read
// fails the step is left as it was.
func (e *Engine) Resolve(ctx context.Context, rs ResolveSpec) (res Result, err error) {
	if rs.Verify == nil {
		return Result{}, fmt.Errorf("%w: resolve needs a verify function", ErrInvalidSpec)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.last == nil || e.last.Status.IsClosed() {
		return Result{}, ErrNothingToResolve
	}
	seq, err := e.seqOf(*e.last)
	if err != nil {
		return Result{}, err
	}
	st := &stepState{e: e, seq: seq, res: Result{Seq: seq, Status: e.last.Status}, started: true}
	fn := rs.Function
	if fn == "" {
		fn = e.last.Function
	}
	sctx, end := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: seq, Kind: e.last.Kind, Function: fn})
	defer telemetry.EndWith(end, &err)()
	sctx = context.WithValue(sctx, stateKey{}, st)
	st.sctx = sctx
	defer func() {
		res = st.res
		telemetry.Annotate(sctx, st.telemetryResult())
	}()
	return res, e.verify(sctx, st, rs.Verify, nil)
}

// gate enforces "a step never starts without the previous one CONFIRMED".
func (e *Engine) gate(afterFailed bool) error {
	if e.last == nil || e.last.Status == model.StepConfirmed {
		return nil
	}
	if e.last.Status == model.StepFailed && afterFailed {
		return nil
	}
	seq, _ := e.seqOf(*e.last)
	return &PreviousNotConfirmedError{Seq: seq, Status: e.last.Status}
}

// retryAllowance is the one-shot permission AllowAfterFailed puts in a context.
type retryAllowance struct{ used atomic.Bool }

type retryAllowanceKey struct{}

// AllowAfterFailed lets the FIRST step of a RESUMED operation start although the previous step is FAILED, without
// Spec.AfterFailed, for the steps that have no effect on AWS (CONTRACTS, "AfterFailed"). It exists because the alias
// controller (X6) takes the engine and offers no retry flag, and R3 must run a validation again behind its own
// FAILED row. The permission is exact and is spent once:
//
//   - only an engine built with Config.Resume honors it; any other engine refuses the step (ErrInvalidSpec);
//   - only PREFLIGHT, VALIDATE_STAGE and VALIDATE_SERVICE: any other kind is refused (ErrInvalidSpec), so a step
//     with effect (UPDATE_ALIAS, UPDATE_CODE...) never gets it;
//   - only the first step the engine runs, and only when it is of the SAME kind as the FAILED step right before it
//     (otherwise ErrInvalidSpec);
//   - it is consumed by the first Run that sees the context, whatever happens: a later Run with the same context
//     gets nothing from it and meets the ordinary gate (FAILED blocks).
func AllowAfterFailed(ctx context.Context) context.Context {
	return context.WithValue(ctx, retryAllowanceKey{}, &retryAllowance{})
}

// retryPermit applies the permission of ctx to this Run. It reports whether the gate may skip a FAILED step.
// The caller holds e.mu.
func (e *Engine) retryPermit(ctx context.Context, spec Spec) (bool, error) {
	a, _ := ctx.Value(retryAllowanceKey{}).(*retryAllowance)
	if a == nil || a.used.Swap(true) {
		return false, nil
	}
	switch {
	case !e.cfg.Resume:
		return false, fmt.Errorf("%w: AllowAfterFailed is only honored for a resumed operation", ErrInvalidSpec)
	case spec.Kind != model.StepPreflight && spec.Kind != model.StepValidateStage && spec.Kind != model.StepValidateService:
		return false, fmt.Errorf("%w: AllowAfterFailed is only for PREFLIGHT, VALIDATE_STAGE and VALIDATE_SERVICE, not %s", ErrInvalidSpec, spec.Kind)
	case e.ran:
		return false, fmt.Errorf("%w: AllowAfterFailed is only for the first step of a resume", ErrInvalidSpec)
	case e.last != nil && e.last.Status == model.StepFailed && e.last.Kind != spec.Kind:
		return false, fmt.Errorf("%w: AllowAfterFailed retries the same kind as the FAILED step (%s), not %s", ErrInvalidSpec, e.last.Kind, spec.Kind)
	}
	return true, nil
}
