package store

import (
	"context"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// The turn without the reservation (used by `cancel`).
//
// Acquire needs availability AVAILABLE and sets BUSY; TakeOver needs a previous
// owner and an operation that continues; Release frees the service and removes
// activeOperationId. None of them fits a command that must look at a service
// that already has an open operation (BUSY with an expired lease, BLOCKED, or
// AVAILABLE with an open op) and then either close it or leave it exactly as it
// was. These two primitives do that and nothing else: they only ever write the
// lease* attributes, never availability, generation or activeOperationId.

// prevLease is what the row said about the lease before TakeTurn.
type prevLease struct {
	owner, runID string
	expiresAt    int64
}

// TakeTurnWrite builds the write that takes the turn (a new owner and the next
// leaseEpoch, so every writer with an older fence is rejected from then on) from
// the STATE you read (seen). Conditions: the fence of seen, availability,
// generation and activeOperationId as seen (nothing else moved), and either no
// owner at all or an expired lease (leaseExpiresAt < now): a live lease of
// another process is never taken. Changes: leaseOwner, Incr(leaseEpoch),
// leaseExpiresAt = now + 5 min and leaseRunId. availability and activeOperationId
// are NOT touched. seen must have an open operation (activeOperationId).
//
// Unlike TakeOverWrite it also works when seen has no owner. It does not ask
// GitHub: it is safe for a command that only closes an operation that wrote no
// step that touched AWS, because the new epoch fences the old process before the
// command reads the steps.
func (s *Store) TakeTurnWrite(seen model.State, owner Owner) (Write, *Lease, error) {
	if err := owner.valid(); err != nil {
		return Write{}, nil, err
	}
	if seen.PK == "" || seen.SK != model.SKState {
		return Write{}, nil, fmt.Errorf("%w: TakeTurnWrite needs the STATE row that was read", ErrInvalidInput)
	}
	if seen.ActiveOperationID == "" {
		return Write{}, nil, fmt.Errorf("%w: STATE has no open operation, there is no turn to take", ErrInvalidInput)
	}
	if seen.LeaseOwner == owner.Name {
		return Write{}, nil, fmt.Errorf("%w: owner %s already holds the lease", ErrInvalidInput, owner.Name)
	}
	now := s.NowMillis()
	exp := now + LeaseDuration.Milliseconds()
	extra := []Cond{
		Eq(attrAvailability, seen.Availability),
		Eq(attrGeneration, seen.Generation),
		Eq(attrActiveOp, seen.ActiveOperationID),
	}
	if seen.LeaseOwner != "" {
		extra = append(extra, Lt(attrLeaseExpiresAt, now))
	}
	w := UpdateState(seen.PK, Fence{Owner: seen.LeaseOwner, Epoch: seen.LeaseEpoch}, []Change{
		Set(attrLeaseOwner, owner.Name),
		Incr(attrLeaseEpoch, 1),
		Set(attrLeaseExpiresAt, exp),
		Set(attrLeaseRunID, owner.RunID),
	}, extra...)
	l := newLease(s, seen.PK, owner, seen.LeaseEpoch+1, exp)
	l.prev = &prevLease{owner: seen.LeaseOwner, runID: seen.LeaseRunID, expiresAt: seen.LeaseExpiresAt}
	return w, l, nil
}

// TakeTurn reads STATE (consistently) and runs TakeTurnWrite alone. A live lease
// of another process, or any change since the read, is ErrConditionFailed with
// the current row (CurrentState). If the row already says this owner holds the
// lease (an earlier attempt whose answer was lost) it returns that lease; its
// ReturnTurn then removes the lease attributes, because the previous owner is not
// known any more.
func (s *Store) TakeTurn(ctx context.Context, pk string, owner Owner) (*Lease, error) {
	if err := owner.valid(); err != nil {
		return nil, err
	}
	seen, err := s.GetState(ctx, pk)
	if err != nil {
		return nil, err
	}
	if seen.LeaseOwner == owner.Name && seen.LeaseRunID == owner.RunID {
		return newLease(s, pk, owner, seen.LeaseEpoch, seen.LeaseExpiresAt), nil
	}
	w, l, err := s.TakeTurnWrite(seen, owner)
	if err != nil {
		return nil, err
	}
	if err := s.Do(ctx, w); err != nil {
		return nil, err
	}
	return l, nil
}

// ReturnTurnWrite is the write that gives the turn back: fenced with this lease,
// it touches ONLY lease attributes. It puts back the owner, run id and expiry
// that TakeTurn found (so a later takeover or resume asks GitHub about the real
// previous run and finds the lease expired, as before), or removes them if there
// was none. leaseEpoch stays at the new turn. availability, generation and
// activeOperationId are never written.
func (l *Lease) ReturnTurnWrite() Write {
	if l.prev == nil || l.prev.owner == "" {
		return UpdateState(l.PK, l.Fence(), []Change{
			Remove(attrLeaseOwner), Remove(attrLeaseExpiresAt), Remove(attrLeaseRunID),
		})
	}
	return UpdateState(l.PK, l.Fence(), []Change{
		Set(attrLeaseOwner, l.prev.owner),
		Set(attrLeaseExpiresAt, l.prev.expiresAt),
		Set(attrLeaseRunID, l.prev.runID),
	})
}

// ReturnTurn runs ReturnTurnWrite. The lease is unusable after. A fence that
// fails means somebody else took the turn: ErrLeaseLost, nothing was written.
func (l *Lease) ReturnTurn(ctx context.Context) error {
	if err := l.GuardWrite(); err != nil {
		return err
	}
	if err := l.s.Do(ctx, l.ReturnTurnWrite()); err != nil {
		return l.lostIfRefused(err)
	}
	l.setExpiry(0)
	l.mu.Lock()
	l.released = true
	l.mu.Unlock()
	return nil
}

// YieldWrite is the write that lets go of the reservation of an operation that stays open: fenced
// with this lease, it removes ONLY leaseOwner, leaseExpiresAt and leaseRunId. availability (BUSY),
// activeOperationId, generation and leaseEpoch are kept, so the next holder (resume, rollback,
// takeover) takes the turn at once with TakeTurnWrite instead of waiting for the expiry. It is
// refused unless the service is BUSY (a BLOCKED service keeps its lease).
func (l *Lease) YieldWrite() Write {
	return UpdateState(l.PK, l.Fence(), []Change{
		Remove(attrLeaseOwner), Remove(attrLeaseExpiresAt), Remove(attrLeaseRunID),
		Set("yieldedRunId", l.RunID),
	}, Eq(attrAvailability, model.AvailabilityBusy))
}

// Yield runs YieldWrite. The lease is unusable after. A fence that fails means somebody else holds
// the turn: ErrLeaseLost, nothing was written.
func (l *Lease) Yield(ctx context.Context) error {
	if err := l.GuardWrite(); err != nil {
		return err
	}
	if err := l.s.Do(ctx, l.YieldWrite()); err != nil {
		return l.lostIfRefused(err)
	}
	l.setExpiry(0)
	l.mu.Lock()
	l.released = true
	l.mu.Unlock()
	return nil
}
