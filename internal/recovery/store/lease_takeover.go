package store

import (
	"context"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// TakeOverWrite builds the primitive takeover from the STATE you read (seen).
// R2 calls it only after GitHub confirmed that the run in seen.LeaseRunID ended:
// this package never asks GitHub, and an expired lease alone proves nothing about
// the previous process.
//
// Conditions: the fence {seen.LeaseOwner, seen.LeaseEpoch} (CH-04.3: of two
// simultaneous takeovers that read epoch N only the first writes "N+1 if still
// N"; CH-04.4: a renewal that got in first changes leaseExpiresAt and a
// renewal that comes later fails the fence) and leaseExpiresAt < now (the lease
// expired). The new owner replaces the old one: Incr(leaseEpoch), Set owner,
// expiry now + 5 min and leaseRunId. availability and activeOperationId are
// kept: the run continues under a new turn.
//
// Join it with Create(step TAKEOVER) in one Transact (rule 2). The Lease is valid
// only if the write was applied. ErrInvalidInput if seen has no owner (nothing to
// take over: a free service is acquired, not taken over).
func (s *Store) TakeOverWrite(seen model.State, owner Owner) (Write, *Lease, error) {
	if err := owner.valid(); err != nil {
		return Write{}, nil, err
	}
	if seen.PK == "" || seen.SK != model.SKState {
		return Write{}, nil, fmt.Errorf("%w: TakeOverWrite needs the STATE row that was read", ErrInvalidInput)
	}
	if seen.LeaseOwner == "" {
		return Write{}, nil, fmt.Errorf("%w: STATE has no lease owner, there is nothing to take over", ErrInvalidInput)
	}
	if seen.LeaseOwner == owner.Name {
		return Write{}, nil, fmt.Errorf("%w: owner %s already holds the lease", ErrInvalidInput, owner.Name)
	}
	now := s.NowMillis()
	exp := now + LeaseDuration.Milliseconds()
	w := UpdateState(seen.PK, Fence{Owner: seen.LeaseOwner, Epoch: seen.LeaseEpoch}, []Change{
		Set(attrLeaseOwner, owner.Name),
		Incr(attrLeaseEpoch, 1),
		Set(attrLeaseExpiresAt, exp),
		Set(attrLeaseRunID, owner.RunID),
	}, Lt(attrLeaseExpiresAt, now))
	return w, newLease(s, seen.PK, owner, seen.LeaseEpoch+1, exp), nil
}

// TakeOver reads STATE (consistently) and runs TakeOverWrite alone. A lost race
// or a lease that is not expired is ErrConditionFailed with the current row
// (CurrentState); R2 decides whether to retry. If the row already says this
// owner holds the lease (an earlier attempt whose answer was lost) it returns
// that lease.
func (s *Store) TakeOver(ctx context.Context, pk string, owner Owner) (*Lease, error) {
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
	w, l, err := s.TakeOverWrite(seen, owner)
	if err != nil {
		return nil, err
	}
	if err := s.Do(ctx, w); err != nil {
		return nil, err
	}
	return l, nil
}
