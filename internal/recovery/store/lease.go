package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// The lease (SPEC #guarda, CONTRACTS "Lease"). S2 delivers the primitives and
// the write guard; the renewal goroutine (a context and a ticker every
// RenewEvery) belongs to G1, and asking GitHub whether the previous run ended
// belongs to R2. Nothing here talks to GitHub or to AWS other than DynamoDB.
const (
	// LeaseDuration is how long a lease lasts when nobody renews it.
	LeaseDuration = 5 * time.Minute
	// RenewEvery is how often the holder renews.
	RenewEvery = time.Minute
	// StopWritingUnder: with LESS than this left (strictly less: at exactly
	// 30 s the process may still write) the process stops writing. It is the
	// margin for clock differences between the holder and a taker-over.
	StopWritingUnder = 30 * time.Second
)

// Lease errors; distinguish them with errors.Is.
var (
	// ErrLeaseTooShort: fewer than StopWritingUnder left; stop writing and renew.
	ErrLeaseTooShort = errors.New("store: lease has less than 30s left")
	// ErrLeaseExpired: the lease expired (or was released) as far as this
	// process knows. Renew can still bring it back if nobody took it over.
	ErrLeaseExpired = errors.New("store: lease expired")
	// ErrLeaseLost: DynamoDB said somebody else holds the lease (a takeover
	// moved the epoch). Final: the process must stop; Guard fails from now on.
	ErrLeaseLost = errors.New("store: lease lost to another owner")
)

// Attribute names used by the lease writes (dynamodbav names of model.State).
const (
	attrAvailability   = "availability"
	attrGeneration     = "generation"
	attrActiveOp       = "activeOperationId"
	attrLeaseExpiresAt = "leaseExpiresAt"
	attrLeaseRunID     = "leaseRunId"
)

// Owner is the identity of one process in the lease. Two processes with the
// same Name are indistinguishable to the store (S1 doc: own-write criterion), so
// Name embeds a per-process execution id: build it with NewOwner.
type Owner struct {
	// Name is STATE.leaseOwner: "<runID>/<attempt>/<execID>".
	Name string
	// RunID is STATE.leaseRunId: "<runID>/<attempt>", what takeover asks GitHub about.
	RunID string
}

// NewOwner builds the unique owner of a process: runID and attempt are the
// GitHub job run and attempt (both >= 1), execID identifies this execution
// (NewExecID); the same run and attempt in two processes still differ.
func NewOwner(runID int64, attempt int, execID string) (Owner, error) {
	if runID < 1 || attempt < 1 {
		return Owner{}, fmt.Errorf("%w: run id and attempt must be >= 1, got %d/%d", ErrInvalidInput, runID, attempt)
	}
	if strings.TrimSpace(execID) == "" {
		return Owner{}, fmt.Errorf("%w: owner needs an execution id", ErrInvalidInput)
	}
	runRef := fmt.Sprintf("%d/%d", runID, attempt)
	return Owner{Name: runRef + "/" + execID, RunID: runRef}, nil
}

// NewExecID returns a random execution id (128 bits, hex) for NewOwner.
func NewExecID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("store: no randomness for an execution id: %v", err)) // crypto/rand does not fail on supported platforms
	}
	return hex.EncodeToString(b[:])
}

func (o Owner) valid() error {
	if o.Name == "" || o.RunID == "" {
		return fmt.Errorf("%w: owner needs a name and a run id (use NewOwner)", ErrInvalidInput)
	}
	return nil
}

// Lease is a held lease: the identity (owner, epoch) every write by this process
// must carry, and the expiry this process knows. A Lease is safe for concurrent
// use (G1's renewal goroutine and the step engine share it). Do not copy it.
type Lease struct {
	// PK, Owner, RunID and Epoch never change for one Lease; a takeover makes a new one.
	PK    string
	Owner string
	RunID string
	Epoch int64

	s         *Store
	mu        sync.Mutex
	expiresAt int64 // epoch ms, as last confirmed by DynamoDB
	lost      bool
	released  bool
	prev      *prevLease // set by TakeTurn: the lease that ReturnTurn puts back
}

func newLease(s *Store, pk string, o Owner, epoch, expiresAt int64) *Lease {
	return &Lease{PK: pk, Owner: o.Name, RunID: o.RunID, Epoch: epoch, s: s, expiresAt: expiresAt}
}

// Fence is the identity for UpdateState: Fence{Owner, Epoch}.
func (l *Lease) Fence() Fence { return Fence{Owner: l.Owner, Epoch: l.Epoch} }

// ExpiresAt is the expiry (epoch ms) this process last confirmed.
func (l *Lease) ExpiresAt() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.expiresAt
}

func (l *Lease) stateKey() model.Key { return model.Key{PK: l.PK, SK: model.SKState} }

// Two guards, two jobs:
//
//   - Guard / GuardAt protect AWS (rule 5): they refuse with less than
//     StopWritingUnder left. X1 calls Guard immediately before every call that
//     changes AWS.
//   - GuardWrite protects DynamoDB writes (Transact, TransactState): it refuses
//     only a lease already known to be lost or released. The 30 s margin does not
//     apply to them: annotating an INTENT, moving a step to UNKNOWN or FAILED, or
//     blocking with a reason must still be recorded when the lease is short, and
//     the fence in the condition (owner and epoch in DynamoDB) is what decides.
//
// Inherent window: Guard checks the lease, then the caller calls AWS; between
// the two the process can freeze and wake after a takeover. DynamoDB writes are
// protected by the fence, but Lambda knows nothing of our lease (CH-01.6): that
// call is covered by RevisionId (X7) and the final verification against AWS. So
// X1 must keep the AWS call right after Guard, with no I/O in between.

// Guard is the guard before an AWS write (rule 5). It uses the store's clock.
func (l *Lease) Guard() error { return l.GuardAt(l.s.Now()) }

// GuardStrong is Guard plus a consistent read of STATE (DEV-898): the owner and the epoch there must still be this
// process's. Use it right before a call that destroys something and that Lambda cannot fence with a RevisionId
// (DeleteFunction, deleting a version, deleting an event source mapping): a process that froze and woke up after a
// takeover passes Guard (it never calls DynamoDB) but not this. A refusal that proves another owner marks the lease
// lost, like a refused write. A read that fails refuses too (fail closed), without marking anything lost.
func (l *Lease) GuardStrong(ctx context.Context) error {
	if err := l.Guard(); err != nil {
		return err
	}
	st, err := l.s.GetStateRaw(ctx, l.PK)
	if err != nil {
		return fmt.Errorf("store: lease check against DynamoDB failed, the call is not sent: %w", err)
	}
	if st.LeaseOwner != l.Owner || st.LeaseEpoch != l.Epoch {
		l.markLost()
		return fmt.Errorf("%w (epoch %d, DynamoDB holds epoch %d)", ErrLeaseLost, l.Epoch, st.LeaseEpoch)
	}
	return nil
}

// GuardWrite is the guard before a DynamoDB write. It does NOT mean "reserva
// vigente" (a current lease); for calls to AWS use Guard. It only means "I have
// not lost the lease and have not released it": the 30 s margin stops AWS calls
// only, and in DynamoDB the fence (the STATE Check in the transaction) decides.
// It fails with ErrLeaseLost if
// DynamoDB already said another owner holds the lease, and with ErrLeaseExpired
// if this lease was released; otherwise it lets the fence decide. It never calls
// DynamoDB and ignores the clock.
func (l *Lease) GuardWrite() error {
	l.mu.Lock()
	lost, released := l.lost, l.released
	l.mu.Unlock()
	switch {
	case lost:
		return fmt.Errorf("%w (epoch %d)", ErrLeaseLost, l.Epoch)
	case released:
		return fmt.Errorf("%w: the lease was released", ErrLeaseExpired)
	}
	return nil
}

// GuardAt is Guard at a given time. It returns ErrLeaseLost if DynamoDB already
// told this process it lost the lease, ErrLeaseExpired when no time is left (or
// the lease was released), ErrLeaseTooShort when less than StopWritingUnder is
// left, and nil otherwise. It never calls DynamoDB.
func (l *Lease) GuardAt(now time.Time) error {
	l.mu.Lock()
	lost, exp := l.lost, l.expiresAt
	l.mu.Unlock()
	if lost {
		return fmt.Errorf("%w (epoch %d)", ErrLeaseLost, l.Epoch)
	}
	left := time.Duration(exp-now.UnixMilli()) * time.Millisecond
	switch {
	case left <= 0:
		return fmt.Errorf("%w: expired %s ago", ErrLeaseExpired, -left)
	case left < StopWritingUnder:
		return fmt.Errorf("%w: %s left, the minimum to write is %s", ErrLeaseTooShort, left, StopWritingUnder)
	}
	return nil
}

func (l *Lease) markLost() {
	l.mu.Lock()
	l.lost = true
	l.mu.Unlock()
}

func (l *Lease) setExpiry(ms int64) {
	l.mu.Lock()
	if ms > l.expiresAt || ms == 0 {
		l.expiresAt = ms
	}
	l.mu.Unlock()
}

// renew is Renew without telemetry (see lease_telemetry.go for the contract).
func (l *Lease) renew(ctx context.Context) (WriteInfo, error) {
	l.mu.Lock()
	lost := l.lost
	l.mu.Unlock()
	if lost {
		return WriteInfo{}, fmt.Errorf("%w: cannot renew", ErrLeaseLost)
	}
	exp := l.s.NowMillis() + LeaseDuration.Milliseconds()
	info, err := l.s.DoInfo(ctx, UpdateState(l.PK, l.Fence(), []Change{Set(attrLeaseExpiresAt, exp)}))
	if err != nil {
		return info, l.lostIfRefused(err)
	}
	l.setExpiry(exp)
	return info, nil
}

// lostIfRefused marks the lease lost when the error is a verdict of the fence.
func (l *Lease) lostIfRefused(err error) error {
	if errors.Is(err, ErrConditionFailed) || errors.Is(err, ErrTransactionCanceled) {
		l.markLost()
		return fmt.Errorf("%w: %w", ErrLeaseLost, err)
	}
	return err
}

// ReleaseWrite is the release as a Write (to join a transaction, for example the
// close of S5, rule 2): fenced with this lease, it removes leaseOwner,
// leaseExpiresAt, leaseRunId and activeOperationId, sets availability =
// AVAILABLE and keeps leaseEpoch. extra changes (generation = base+1, baselineRef)
// are added to the same write; they must not repeat those attributes. S5's close
// writes exactly this shape (the same four Remove and availability = AVAILABLE,
// plus generation, baselineRef); prefer this method to a copy, so they cannot
// diverge. After a
// transaction that contains it succeeds, drop the Lease (it holds nothing now).
func (l *Lease) ReleaseWrite(extra ...Change) Write {
	changes := append([]Change{
		Remove(attrLeaseOwner),
		Remove(attrLeaseExpiresAt),
		Remove(attrLeaseRunID),
		Remove(attrActiveOp),
		Set(attrAvailability, model.AvailabilityAvailable),
	}, extra...)
	return UpdateState(l.PK, l.Fence(), changes)
}

// Release frees the service (ReleaseWrite alone). The lease is unusable after.
func (l *Lease) Release(ctx context.Context) error {
	_, err := l.ReleaseInfo(ctx)
	return err
}

// ReleaseInfo is Release plus what the write did (S1's WriteInfo), for the
// caller that owns the span to annotate.
func (l *Lease) ReleaseInfo(ctx context.Context) (WriteInfo, error) {
	info, err := l.s.DoInfo(ctx, l.ReleaseWrite())
	if err != nil {
		return info, l.lostIfRefused(err)
	}
	l.setExpiry(0)
	l.mu.Lock()
	l.released = true
	l.mu.Unlock()
	return info, nil
}

// FenceCheck is a Check on STATE that holds only while this lease is the current
// one (leaseOwner and leaseEpoch both equal). It is how a write to OP, FUNCTION
// or STEP carries the epoch: those rows are fenced by joining the transaction
// that writes them (race rule 2), because a write guarded only by the epoch the
// row itself records (Step.leaseEpoch) would not stop a replaced process
// updating a step it wrote earlier. FenceCheck is valid only inside Transact.
func (l *Lease) FenceCheck() Write {
	return Check(l.stateKey(), And(Eq(attrLeaseOwner, l.Owner), Eq(attrLeaseEpoch, l.Epoch)))
}

// Fenced returns the writes preceded by FenceCheck, ready for Store.Transact.
// Do not include a write to STATE (UpdateState has its own fence, and a
// transaction cannot touch an item twice).
func (l *Lease) Fenced(ws ...Write) []Write {
	return append([]Write{l.FenceCheck()}, ws...)
}

// Transact is the way a lease holder writes OP, FUNCTION, STEP and REQUEST rows:
// it runs GuardWrite (not the 30 s Guard, see above), then the writes in one
// transaction under FenceCheck. If the fence fails the lease is marked lost and
// the error wraps ErrLeaseLost and ErrTransactionCanceled. A transaction canceled
// for TransactionConflict or throttling is returned untyped (transient): retry.
// To change STATE too (OP=BLOCKED with STATE=BLOCKED) use TransactState.
func (l *Lease) Transact(ctx context.Context, ws ...Write) error {
	_, err := l.TransactInfo(ctx, ws...)
	return err
}

// TransactInfo is Transact plus what the write did (S1's WriteInfo: own replay
// and number of items, the fence check included), for the caller that owns the
// span (X1, S5) to annotate with telemetry.DBInfo.
func (l *Lease) TransactInfo(ctx context.Context, ws ...Write) (WriteInfo, error) {
	if err := l.GuardWrite(); err != nil {
		return WriteInfo{}, err
	}
	info, err := l.s.TransactInfo(ctx, l.Fenced(ws...)...)
	var tce *TransactionCanceledError
	if errors.As(err, &tce) && len(tce.Reasons) > 0 && tce.Reasons[0].ConditionFailed() {
		return info, l.lostIfRefused(err) // the fence (index 0) failed
	}
	return info, err
}

// TransactState is Transact for a transaction that also changes STATE: it builds
// the STATE write itself, fenced with this lease (UpdateState(pk, Fence(),
// changes, conds...); a STATE write that keeps the identity needs at least one
// Set), and runs it first with ws in one transaction. ws must not touch STATE.
// If it is canceled, the lease is marked lost only when the STATE row shows
// another owner or epoch; a failed extra condition (conds) is a plain
// ErrTransactionCanceled and the lease stays usable. Same GuardWrite as Transact.
//
// changes are annotations of STATE (availability, blockReason-like fields,
// baselineRef): they must not touch leaseOwner or leaseEpoch nor Incr the epoch
// (the write keeps the lease identity; S1 refuses Incr there). Acquire, takeover
// and release have their own forms.
func (l *Lease) TransactState(ctx context.Context, changes []Change, conds []Cond, ws ...Write) error {
	_, err := l.TransactStateInfo(ctx, changes, conds, ws...)
	return err
}

// TransactStateInfo is TransactState plus what the write did (S1's WriteInfo).
func (l *Lease) TransactStateInfo(ctx context.Context, changes []Change, conds []Cond, ws ...Write) (WriteInfo, error) {
	if err := l.GuardWrite(); err != nil {
		return WriteInfo{}, err
	}
	all := append([]Write{UpdateState(l.PK, l.Fence(), changes, conds...)}, ws...)
	info, err := l.s.TransactInfo(ctx, all...)
	var tce *TransactionCanceledError
	if errors.As(err, &tce) && len(tce.Reasons) > 0 && tce.Reasons[0].ConditionFailed() {
		// Lost only when the row decodes and shows another identity. A missing
		// or undecodable row, or a failed extra condition, proves nothing about
		// who holds the lease: return the error as it is.
		var cur model.State
		if tce.Reasons[0].Decode(&cur) == nil && (cur.LeaseOwner != l.Owner || cur.LeaseEpoch != l.Epoch) {
			return info, l.lostIfRefused(err)
		}
	}
	return info, err
}

// CurrentState extracts the STATE row from an ErrConditionFailed or
// ErrTransactionCanceled returned by an acquire, takeover or renewal: it names
// the run that holds the service ("busy by deploy X").
func CurrentState(err error) (model.State, bool) {
	var st model.State
	var cf *ConditionFailedError
	if errors.As(err, &cf) && cf.Key.SK == model.SKState {
		return st, cf.Decode(&st) == nil
	}
	var tce *TransactionCanceledError
	if errors.As(err, &tce) {
		for _, r := range tce.Reasons {
			if r.Key.SK == model.SKState && r.Item != nil {
				return st, r.Decode(&st) == nil
			}
		}
	}
	return model.State{}, false
}

// AcquireWrite builds the write that takes the lease from the STATE you read
// (seen). Conditions: availability = AVAILABLE and generation = baseGeneration
// (CH-04.1: only one of two simultaneous deploys gets in; CH-04.2: a deploy that
// closed since the plan was built makes it fail), plus the fence of seen. Changes:
// the owner is new, so leaseEpoch uses Incr (allowed only because the identity
// changes); Set leaseOwner, availability = BUSY, leaseExpiresAt = now + 5 min,
// leaseRunId and activeOperationId (operationID may be empty).
//
// Join it with Create(op), Create(request) in one Transact (rule 2). The returned
// Lease is valid only if that write was applied; its expiry is computed now.
// On a lost race the error is ErrConditionFailed / ErrTransactionCanceled; read
// the winner's row with CurrentState.
func (s *Store) AcquireWrite(seen model.State, owner Owner, baseGeneration int64, operationID string) (Write, *Lease, error) {
	if err := owner.valid(); err != nil {
		return Write{}, nil, err
	}
	if seen.PK == "" || seen.SK != model.SKState {
		return Write{}, nil, fmt.Errorf("%w: AcquireWrite needs the STATE row that was read", ErrInvalidInput)
	}
	if seen.LeaseOwner == owner.Name {
		return Write{}, nil, fmt.Errorf("%w: owner %s already holds the lease", ErrInvalidInput, owner.Name)
	}
	exp := s.NowMillis() + LeaseDuration.Milliseconds()
	w := UpdateState(seen.PK, Fence{Owner: seen.LeaseOwner, Epoch: seen.LeaseEpoch}, []Change{
		Set(attrLeaseOwner, owner.Name),
		Incr(attrLeaseEpoch, 1),
		Set(attrAvailability, model.AvailabilityBusy),
		Set(attrLeaseExpiresAt, exp),
		Set(attrLeaseRunID, owner.RunID),
		Set(attrActiveOp, operationID),
	}, Eq(attrAvailability, model.AvailabilityAvailable), Eq(attrGeneration, baseGeneration))
	return w, newLease(s, seen.PK, owner, seen.LeaseEpoch+1, exp), nil
}

// maxAcquireTries bounds the re-read loop of Acquire.
const maxAcquireTries = 3

// acquire is Acquire without telemetry (see lease_telemetry.go for the contract).
func (s *Store) acquire(ctx context.Context, pk string, owner Owner, baseGeneration int64, operationID string) (*Lease, WriteInfo, error) {
	if err := owner.valid(); err != nil {
		return nil, WriteInfo{}, err
	}
	var (
		lastErr error
		info    WriteInfo // of the last write sent
	)
	for range maxAcquireTries {
		seen, err := s.GetState(ctx, pk)
		if err != nil {
			return nil, info, err
		}
		if seen.LeaseOwner == owner.Name && seen.LeaseRunID == owner.RunID &&
			seen.Availability == model.AvailabilityBusy && seen.Generation == baseGeneration && seen.ActiveOperationID == operationID {
			return newLease(s, pk, owner, seen.LeaseEpoch, seen.LeaseExpiresAt), info, nil
		}
		w, l, err := s.AcquireWrite(seen, owner, baseGeneration, operationID)
		if err != nil {
			return nil, info, err
		}
		if info, err = s.DoInfo(ctx, w); err == nil {
			return l, info, nil
		}
		lastErr = err
		cur, ok := CurrentState(err)
		if !errors.Is(err, ErrConditionFailed) || !ok ||
			cur.Availability != model.AvailabilityAvailable || cur.Generation != baseGeneration {
			return nil, info, err
		}
	}
	return nil, info, lastErr
}
