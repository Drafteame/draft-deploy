package store

import (
	"context"
	"errors"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Telemetry of the lease (CONTRACTS, "Telemetry"): S2 owns the spans
// recovery.lease.acquire and recovery.lease.renew and the events lease.renew_failed
// and lease.lost. Only catalog attributes are written (telemetry.LeaseInfo); the
// owner name, which embeds the execution id, is never an attribute. Lease.Release,
// Transact and TransactState open no span: their callers' spans (X1 intent and
// confirm, S5 close) own them. The ...Info variants that return S1's WriteInfo
// wait for S1 to publish it.

func init() {
	// S2 teaches telemetry its own sentinel: a lost lease is a failed fence, that
	// is conditional_failed. The store's sentinels are registered by S1
	// (store_telemetry.go); ErrLeaseLost needs its own entry because it can be
	// returned without wrapping any of them (a lease already known to be lost).
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrLeaseLost) {
			return telemetry.ClassConditionalFailed, true
		}
		return "", false
	})
}

// Acquire reads STATE (consistently) and runs AcquireWrite alone. If the write
// loses only because another deploy acquired and released in between (the row is
// AVAILABLE again at the same generation) it re-reads and tries again, at most
// maxAcquireTries times; any other loss is returned as is. If the row already
// says this very owner holds the lease for this operation (an earlier attempt
// whose answer was lost), it returns that lease: owners are unique per process,
// so it cannot be someone else's.
//
// It opens recovery.lease.acquire with lease.outcome: acquired, busy (another
// run holds a live lease; lease.holder.run_id names it) or
// stale_takeover_required (the holder's lease expired: R2 must take over).
func (s *Store) Acquire(ctx context.Context, pk string, owner Owner, baseGeneration int64, operationID string) (l *Lease, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanLeaseAcquire)
	defer telemetry.EndWith(end, &err)()
	var info WriteInfo
	l, info, err = s.acquire(ctx, pk, owner, baseGeneration, operationID)
	annotateDB(ctx, info, err)
	switch {
	case err == nil:
		telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseAcquired, Epoch: l.Epoch})
	default:
		if cur, ok := CurrentState(err); ok && errors.Is(err, ErrConditionFailed) && cur.Availability != model.AvailabilityAvailable && cur.LeaseOwner != "" {
			out := telemetry.LeaseBusy
			if cur.LeaseExpiresAt < s.NowMillis() {
				out = telemetry.LeaseStaleTakeoverRequired
			}
			telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: out, HolderRunID: cur.LeaseRunID})
		}
	}
	return l, err
}

// Renew extends the lease to now + LeaseDuration. The write is fenced with this
// lease's own owner and epoch and only Sets the computed expiry: the identity is
// kept, so it never Incrs (S1 rule). If a takeover got in first the fence fails
// and the result is ErrConditionFailed wrapped with ErrLeaseLost (CH-04.4): the
// caller must stop. A transient error leaves the lease as it was; call again
// (a renewal has no side effect to repeat: a lost response is harmless).
//
// Renew after Release returns ErrLeaseLost although nothing was stolen: the
// release removed the owner, so the fence fails. A transient error (throttling,
// TransactionConflict, timeout) is returned untyped and the lease stays usable:
// G1 retries it on its next tick.
//
// Renew is allowed when the local expiry has passed but nobody took the lease:
// the fence is what decides, and a takeover racing with it resolves in DynamoDB.
//
// It opens recovery.lease.renew with lease.outcome (renewed or lost) and
// lease.remaining_ms, the time that was left when the renewal started (how close
// to expiry the holder runs). A failure adds the event lease.renew_failed
// (error.class), and a lost lease also lease.lost (deploy.lease.epoch).
func (l *Lease) Renew(ctx context.Context) error {
	_, err := l.RenewInfo(ctx)
	return err
}

// RenewInfo is Renew plus what the write did (S1's WriteInfo). The same span and
// events are emitted; DBInfo (db.own_write, db.transaction.items,
// db.condition_failed) is written on recovery.lease.renew whenever a write was sent.
func (l *Lease) RenewInfo(ctx context.Context) (winfo WriteInfo, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanLeaseRenew)
	defer telemetry.EndWith(end, &err)()
	left := time.Duration(l.ExpiresAt()-l.s.NowMillis()) * time.Millisecond
	winfo, err = l.renew(ctx)
	annotateDB(ctx, winfo, err)
	info := telemetry.LeaseInfo{Outcome: telemetry.LeaseRenewed, RemainingMS: max(left.Milliseconds(), 0), Epoch: l.Epoch}
	if err != nil {
		telemetry.Event(ctx, telemetry.EventLeaseRenewFailed, telemetry.ErrorClassOf(err))
		info.Outcome = ""
		if errors.Is(err, ErrLeaseLost) {
			info.Outcome = telemetry.LeaseLost
			telemetry.Event(ctx, telemetry.EventLeaseLost, telemetry.LeaseInfo{Epoch: l.Epoch})
		}
	}
	telemetry.Annotate(ctx, info)
	return winfo, err
}

// annotateDB writes DBInfo on the span in ctx for a write that was sent.
// db.condition_failed is true for a refused write and for an own replay (the
// condition failed because the write had already been applied).
func annotateDB(ctx context.Context, info WriteInfo, err error) {
	if info.Items == 0 {
		return // refused before reaching DynamoDB
	}
	failed := errors.Is(err, ErrConditionFailed) || errors.Is(err, ErrTransactionCanceled) || info.OwnReplay
	telemetry.Annotate(ctx, telemetry.DBInfo{ConditionFailed: failed, OwnWrite: info.OwnReplay, TransactionItems: int64(info.Items)})
}
