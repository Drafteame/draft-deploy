package recover

import (
	"context"
	"fmt"
	"sync"

	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// StoreCancelLease is the CancelLease over *store.Store: Acquire takes the turn
// with Store.TakeTurn and Release gives it back with Lease.ReturnTurn. Neither
// changes availability, generation or activeOperationId; the close of cancel is
// the only write that does, and it carries the fence of this turn.
//
// Acquire also succeeds over an expired lease and over a service that nobody
// holds (BUSY or BLOCKED with an expired or missing lease, AVAILABLE with an
// open operation); a live lease of another process fails with the store's
// ErrConditionFailed, which cancel reports as busy.
type StoreCancelLease struct {
	st *store.Store

	mu     sync.Mutex
	leases map[string]*store.Lease // by partition key; the turn of this process
}

// NewStoreCancelLease returns the CancelLease for st.
func NewStoreCancelLease(st *store.Store) *StoreCancelLease {
	return &StoreCancelLease{st: st, leases: map[string]*store.Lease{}}
}

// Acquire implements CancelLease.
func (c *StoreCancelLease) Acquire(ctx context.Context, pk, owner, runID string) (store.Fence, error) {
	l, err := c.st.TakeTurn(ctx, pk, store.Owner{Name: owner, RunID: runID})
	if err != nil {
		return store.Fence{}, err
	}
	c.mu.Lock()
	c.leases[pk] = l
	c.mu.Unlock()
	return l.Fence(), nil
}

// Release implements CancelLease: it gives the turn back. It refuses a fence that
// is not the one Acquire returned for pk.
func (c *StoreCancelLease) Release(ctx context.Context, pk string, fence store.Fence) error {
	c.mu.Lock()
	l := c.leases[pk]
	c.mu.Unlock()
	if l == nil || l.Fence() != fence {
		return fmt.Errorf("recover: no cancel turn held for %s with fence %+v", pk, fence)
	}
	err := l.ReturnTurn(ctx)
	if err == nil {
		c.mu.Lock()
		delete(c.leases, pk)
		c.mu.Unlock()
	}
	return err
}
