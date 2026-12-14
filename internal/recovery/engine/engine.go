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
// # Lanes (contract-15)
//
// A lane is the sequence of steps of one function: Spec.Function. Steps with an
// empty function are the global lane. The lanes run in parallel over one ledger
// with one global step sequence: there may be several open (INTENT or UNKNOWN)
// steps at once, at most one per lane.
//
// A step never starts without the previous step OF ITS LANE CONFIRMED. A FAILED
// previous step also blocks, unless the caller says (Spec.AfterFailed) that this
// step is the decision taken after the failure: a rollback step, or the retry of
// a step that verify found not applied. Only FAILED is skipped: INTENT and
// UNKNOWN always block, whatever the flag says. A global step also needs every
// lane without an open step, and no lane step starts while a global step is open
// (lane steps share, a global step is exclusive). A FAILED step of another lane
// blocks nobody. The engine does not know the direction of the operation, so it
// cannot tell a rollback step from a forward one: the callers (R2, R3, R4, G1)
// must set AfterFailed only on rollback steps or on the explicit retry of a step
// verify found not applied. A closed step is never modified: the retry of a
// FAILED step is a new step. The one other exception is AllowAfterFailed (see
// there): resume only, first step of each lane only, no-effect kinds only. With
// one function (or only the global lane) this is the old rule, step by step.
//
// Concurrency: no engine lock is held during the AWS call, so the minutes-long
// waits of one lane never delay another. What is serialized, in process, is the
// gate check, the step number and the INTENT write (a failed write takes no
// number: the sequence has no gaps), and every DynamoDB write goes through the
// store's write gate (store.Store), the renewal of the lease included. Several
// goroutines may call Run, Resolve, Guard and GuardCall at once; the caller must
// not run two steps of the same lane at once (the second is refused with
// ErrPreviousNotConfirmed).
//
// The cooperative stop (Config.Stopper): Run checks it BEFORE it writes the
// INTENT and returns ErrStopped, with no row and no AWS call; a step already
// started finishes and closes normally. SleepOrStop is the interruptible wait
// for non-mutating waits. It is not a context cancel: losing the lease or
// canceling the context is the other path, which leaves the INTENT rows open.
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
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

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
	// Stopper is the cooperative stop of the run (optional). Once set, Run returns ErrStopped before it writes
	// the INTENT of any step: no row, no AWS call. A step already started is finished normally.
	Stopper *Stopper
}

// Engine records and runs the steps of ONE operation. The steps of one lane (one
// function, Spec.Function) run one at a time; the lanes run in parallel, at most
// one open step per lane. Run and Resolve do not hold any engine lock while the
// AWS call runs: only the gate, the number allocation and the INTENT write are
// serialized (intentMu), and the DynamoDB writes go through the store's write
// gate. A second process on the same operation is stopped by the lease fence and
// by the step's Create condition.
type Engine struct {
	cfg Config
	// intentMu serializes gate check + step number + INTENT write, so the numbers
	// are contiguous (a failed INTENT write takes none) and two Runs of one lane
	// cannot both pass the gate. It is never held during an AWS call.
	intentMu sync.Mutex
	mu       sync.Mutex       // protects lanes and next; held only for field access, never for I/O
	lanes    map[string]*lane // only lanes that have a step in the ledger: last is never nil
	ran      map[string]bool  // lanes where this engine already admitted a step (AllowAfterFailed is for the first one only)
	next     int64
}

// lane is the state of one function inside the operation ("" is the global lane).
type lane struct {
	last *model.Step // last ledger step of the lane, with the revision this process knows
	seq  int64       // its step number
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
	e := &Engine{cfg: cfg, next: 1, lanes: map[string]*lane{}, ran: map[string]bool{}}
	if n := len(steps); n > 0 {
		// The next number follows the very last row, TAKEOVER included: R2 writes
		// its row at the next number and nothing may reuse it.
		seq, err := e.seqOf(steps[n-1])
		if err != nil {
			return nil, err
		}
		e.next = seq + 1
		// But the last STEP of each lane, the one the gate and Resolve look at,
		// ignores TAKEOVER rows (see isLedgerStep). The ledger is in step order, so
		// the last row seen of a function is the last of its lane.
		for _, st := range steps {
			if !isLedgerStep(st) {
				continue
			}
			sq, err := e.seqOf(st)
			if err != nil {
				return nil, err
			}
			row := st
			e.lanes[st.Function] = &lane{last: &row, seq: sq}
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

// Last returns the last step of the ledger (the highest number) as this process
// knows it, whatever its lane. TAKEOVER rows are not steps for this purpose: they
// are skipped. With several lanes in flight it is only one of them: use LastOf or
// Open.
func (e *Engine) Last() (model.Step, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var best *lane
	for _, l := range e.lanes {
		if best == nil || l.seq > best.seq {
			best = l
		}
	}
	if best == nil {
		return model.Step{}, false
	}
	return *best.last, true
}

// LastOf returns the last step of the lane of function fn ("" is the global
// lane), as this process knows it.
func (e *Engine) LastOf(fn string) (model.Step, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if l := e.lanes[fn]; l != nil {
		return *l.last, true
	}
	return model.Step{}, false
}

// Open returns the steps that are still INTENT or UNKNOWN, at most one per lane,
// in step order.
func (e *Engine) Open() []model.Step {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.openLocked()
}

func (e *Engine) openLocked() []model.Step {
	var open []model.Step
	for _, l := range e.lanes {
		if !l.last.Status.IsClosed() {
			open = append(open, *l.last)
		}
	}
	sort.Slice(open, func(i, j int) bool { return open[i].SK < open[j].SK })
	return open
}

// record stores row as the last step of its lane. seq is its number.
func (e *Engine) record(row model.Step, seq int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	l := e.lanes[row.Function]
	if l == nil {
		l = &lane{}
		e.lanes[row.Function] = l
	}
	l.last, l.seq = &row, seq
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

// needsFunction: the kinds that run in a lane (contract-15). With lanes an empty
// STEP.function means the exclusive global lane, so a step that is about one
// function must name it. SYNC_TRIGGERS may leave it empty (it can run per
// function or for the whole service), and the global ones (ENSURE_IAM,
// RECONCILE_HTTP_API) always do.
func needsFunction(k model.StepKind) bool {
	switch k {
	case model.StepCreateFunction, model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion, model.StepDeleteFunction,
		model.StepUpdateAlias, model.StepPreflight, model.StepValidateStage, model.StepValidateService, model.StepUpdateUnpublishedField:
		return true
	}
	return false
}

// stepState is what one Run accumulates.
type stepState struct {
	e       *Engine
	seq     int64
	row     model.Step // the step's own row, as this process knows it (revision included)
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
	// The cooperative stop is checked before anything is written: no row, no call.
	if e.cfg.Stopper.Stopped() && !stopIgnored(ctx) {
		return Result{}, ErrStopped
	}
	// Gate, number and INTENT write are one critical section (never the AWS call).
	intentHeld := true
	if r, _ := ctx.Value(reservedKey{}).(*reservation); r == nil || !r.take() {
		e.intentMu.Lock()
	} // else Reserve already holds it and handed it to this Run
	unlockIntent := func() {
		if intentHeld {
			intentHeld = false
			e.intentMu.Unlock()
		}
	}
	defer unlockIntent()
	if e.cfg.Stopper.Stopped() && !stopIgnored(ctx) { // it may have been set while this Run waited for its turn
		return Result{}, ErrStopped
	}
	seq, err := e.admit(ctx, spec)
	if err != nil {
		return Result{}, err
	}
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
	e.mu.Lock()
	e.next = seq + 1
	e.mu.Unlock()
	e.record(row, seq)
	st.row = row
	unlockIntent() // the INTENT is written: other lanes may now take the next number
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

	if callErr != nil && errors.Is(callErr, ErrStopped) {
		// A non-mutating wait gave way to the cooperative stop: no effect on AWS, the step closes FAILED and says so.
		if err = e.close(sctx, st, model.StepFailed, AbortedResult); err != nil {
			return res, err
		}
		return res, &StepFailedError{Seq: seq, Err: callErr}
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

// reservation is the hold Reserve takes on the step numbering; the first Run that carries it takes the hold over.
type reservation struct {
	mu   sync.Mutex
	held bool
}

type reservedKey struct{}

func (r *reservation) take() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	was := r.held
	r.held = false
	return was
}

// Reserve is for a step whose Desired (or call) must carry its own step number before Run, as PUBLISH_VERSION does (the
// number goes in the description of the version it publishes, so a verify can find it). It holds the numbering of
// every lane and returns the number the next Run of the returned context will get; that Run (the first one that
// receives the context) takes the hold over and releases it when its INTENT is written. release must be called
// (defer) in every case: it only lets go of a hold no Run took. Nothing may wait for another lane between Reserve
// and Run.
func (e *Engine) Reserve(ctx context.Context) (rctx context.Context, next int64, release func()) {
	e.intentMu.Lock()
	r := &reservation{held: true}
	e.mu.Lock()
	next = e.next
	e.mu.Unlock()
	return context.WithValue(ctx, reservedKey{}, r), next, func() {
		if r.take() {
			e.intentMu.Unlock()
		}
	}
}

// ResolveSpec resolves the pending step of a resumed operation.
type ResolveSpec struct {
	// Function is the lane to resolve: its open step is the one closed. When it names no lane with an open
	// step, or is empty, the open step of the operation is resolved, which must be the only one (several open
	// lanes need a name: ErrInvalidSpec). It also labels the span; empty: the function stored in the step row.
	Function string
	Verify   VerifyFunc
}

// Resolve closes the open step of a lane (see ResolveSpec.Function), INTENT or UNKNOWN (a cut
// process left it so): it reads AWS (ResolveSpec.Verify) and closes it CONFIRMED
// if the change is there or FAILED (ErrNotApplied) if it is not. When the read
// fails the step is left as it was.
func (e *Engine) Resolve(ctx context.Context, rs ResolveSpec) (res Result, err error) {
	if rs.Verify == nil {
		return Result{}, fmt.Errorf("%w: resolve needs a verify function", ErrInvalidSpec)
	}
	pending, err := e.pendingFor(rs.Function)
	if err != nil {
		return Result{}, err
	}
	seq, err := e.seqOf(pending)
	if err != nil {
		return Result{}, err
	}
	st := &stepState{e: e, seq: seq, row: pending, res: Result{Seq: seq, Status: pending.Status}, started: true}
	fn := rs.Function
	if fn == "" {
		fn = pending.Function
	}
	sctx, end := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: seq, Kind: pending.Kind, Function: fn})
	defer telemetry.EndWith(end, &err)()
	sctx = context.WithValue(sctx, stateKey{}, st)
	st.sctx = sctx
	defer func() {
		res = st.res
		telemetry.Annotate(sctx, st.telemetryResult())
	}()
	return res, e.verify(sctx, st, rs.Verify, nil)
}

// admit is the gate plus the number: under intentMu it checks the lane rules, spends the
// AllowAfterFailed permission and returns the number the step will take. Nothing is
// consumed: e.next only moves when the INTENT is written.
func (e *Engine) admit(ctx context.Context, spec Spec) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	afterFailed, err := e.retryPermit(ctx, spec)
	if err != nil {
		return 0, err
	}
	if err := e.gate(spec.Function, spec.AfterFailed || afterFailed); err != nil {
		return 0, err
	}
	e.ran[spec.Function] = true
	return e.next, nil
}

// pendingFor picks the step Resolve closes. fn is the lane to resolve; when it names a lane with an open
// step that one is taken. Otherwise (fn empty, or only a label for telemetry) the open step of the
// operation, which must be unique: with several lanes open the caller has to say which.
func (e *Engine) pendingFor(fn string) (model.Step, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if l := e.lanes[fn]; fn != "" && l != nil && !l.last.Status.IsClosed() {
		return *l.last, nil
	}
	switch open := e.openLocked(); len(open) {
	case 0:
		return model.Step{}, ErrNothingToResolve
	case 1:
		return open[0], nil
	default:
		return model.Step{}, fmt.Errorf("%w: %d steps are open (%s...), name the function to resolve", ErrInvalidSpec, len(open), open[0].SK)
	}
}

// gate enforces "a step never starts without the previous one CONFIRMED", per lane (contract-15):
//   - a step needs the previous step of its own lane CONFIRMED (FAILED only with afterFailed);
//   - a global step (fn empty) needs every lane without an open (INTENT/UNKNOWN) step;
//   - a lane step needs the global lane without an open step.
//
// A closed FAILED row of another lane does not block (a superseded failure of lane A never blocks lane B).
// The caller holds e.mu.
func (e *Engine) gate(fn string, afterFailed bool) error {
	if l := e.lanes[fn]; l != nil {
		switch l.last.Status {
		case model.StepConfirmed:
		case model.StepFailed:
			if !afterFailed {
				return &PreviousNotConfirmedError{Seq: l.seq, Status: l.last.Status}
			}
		default:
			return &PreviousNotConfirmedError{Seq: l.seq, Status: l.last.Status}
		}
	}
	var blocker *lane
	for name, l := range e.lanes {
		if name == fn || l.last.Status.IsClosed() || (fn != "" && name != "") {
			continue // own lane done above; lane steps share (only the global lane excludes them)
		}
		if blocker == nil || l.seq < blocker.seq {
			blocker = l
		}
	}
	if blocker != nil {
		return &PreviousNotConfirmedError{Seq: blocker.seq, Status: blocker.last.Status}
	}
	return nil
}

// retryAllowance is the one-shot permission AllowAfterFailed puts in a context.
type retryAllowance struct {
	mu   sync.Mutex
	used map[string]bool // lanes whose permission is spent
}

// spend uses the permission of the lane of function fn; it reports whether it was still there.
func (a *retryAllowance) spend(fn string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.used[fn] {
		return false
	}
	if a.used == nil {
		a.used = map[string]bool{}
	}
	a.used[fn] = true
	return true
}

type retryAllowanceKey struct{}

// AllowAfterFailed lets the FIRST step of a RESUMED operation start although the previous step is FAILED, without
// Spec.AfterFailed, for the steps that have no effect on AWS (CONTRACTS, "AfterFailed"). It exists because the alias
// controller (X6) takes the engine and offers no retry flag, and R3 must run a validation again behind its own
// FAILED row. The permission is exact and is spent once:
//
//   - only an engine built with Config.Resume honors it; any other engine refuses the step (ErrInvalidSpec);
//   - only PREFLIGHT, VALIDATE_STAGE and VALIDATE_SERVICE: any other kind is refused (ErrInvalidSpec), so a step
//     with effect (UPDATE_ALIAS, UPDATE_CODE...) never gets it;
//   - only the first step the engine runs in its lane (the function of the step), and only when it is of the SAME
//     kind as the FAILED step right before it in that lane (otherwise ErrInvalidSpec);
//   - it is consumed per lane (contract-15) by the first Run of that lane that sees the context, whatever happens: a
//     later Run of the same lane with the same context gets nothing from it and meets the ordinary gate (FAILED
//     blocks). A Run of another lane has its own permission: a step of a lane that did not fail cannot use up the
//     one of the lane that did.
func AllowAfterFailed(ctx context.Context) context.Context {
	return context.WithValue(ctx, retryAllowanceKey{}, &retryAllowance{})
}

// retryPermit applies the permission of ctx to this Run. It reports whether the gate may skip a FAILED step.
// The caller holds e.mu.
func (e *Engine) retryPermit(ctx context.Context, spec Spec) (bool, error) {
	a, _ := ctx.Value(retryAllowanceKey{}).(*retryAllowance)
	if a == nil || !a.spend(spec.Function) {
		return false, nil
	}
	switch {
	case !e.cfg.Resume:
		return false, fmt.Errorf("%w: AllowAfterFailed is only honored for a resumed operation", ErrInvalidSpec)
	case spec.Kind != model.StepPreflight && spec.Kind != model.StepValidateStage && spec.Kind != model.StepValidateService:
		return false, fmt.Errorf("%w: AllowAfterFailed is only for PREFLIGHT, VALIDATE_STAGE and VALIDATE_SERVICE, not %s", ErrInvalidSpec, spec.Kind)
	}
	l := e.lanes[spec.Function]
	switch {
	case e.ran[spec.Function]:
		return false, fmt.Errorf("%w: AllowAfterFailed is only for the first step of each lane of a resume", ErrInvalidSpec)
	case l != nil && l.last.Status == model.StepFailed && l.last.Kind != spec.Kind:
		return false, fmt.Errorf("%w: AllowAfterFailed retries the same kind as the FAILED step (%s), not %s", ErrInvalidSpec, l.last.Kind, spec.Kind)
	}
	return true, nil
}
