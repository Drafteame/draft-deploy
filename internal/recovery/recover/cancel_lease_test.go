package recover

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

var _ CancelLease = (*StoreCancelLease)(nil)

func TestStoreCancelLeaseTakesAndReturnsWithoutTouchingAvailability(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	before, _ := e.st.GetState(t.Context(), pk)
	l := NewStoreCancelLease(e.st)

	fence, err := l.Acquire(t.Context(), pk, "cancel:9/1:aa", "9/1")
	if err != nil {
		t.Fatal(err)
	}
	held, _ := e.st.GetState(t.Context(), pk)
	if fence.Owner != "cancel:9/1:aa" || fence.Epoch != before.LeaseEpoch+1 || held.LeaseOwner != fence.Owner || held.Availability != before.Availability || held.ActiveOperationID != "op1" {
		t.Fatalf("fence %+v state %+v", fence, held)
	}
	if err := l.Release(t.Context(), pk, fence); err != nil {
		t.Fatal(err)
	}
	after, _ := e.st.GetState(t.Context(), pk)
	if after.Availability != model.AvailabilityBusy || after.ActiveOperationID != "op1" || after.Generation != before.Generation {
		t.Fatalf("availability/op/generation changed: %+v", after)
	}
	if after.LeaseOwner != "run-old" || after.LeaseRunID != "5/1" || after.LeaseExpiresAt != before.LeaseExpiresAt || after.LeaseEpoch != before.LeaseEpoch+1 {
		t.Fatalf("lease not put back: %+v", after)
	}
}

func TestStoreCancelLeaseRefusesALiveLease(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, model.AvailabilityBusy, "op1")
	st.LeaseOwner, st.LeaseEpoch, st.LeaseExpiresAt = "run-live", 4, statusTestNow.UnixMilli()+60_000
	e.put(st, statusTestOp(pk, "op1", model.OpRunning))
	if _, err := NewStoreCancelLease(e.st).Acquire(t.Context(), pk, "cancel:9/1:aa", "9/1"); !errors.Is(err, store.ErrConditionFailed) {
		t.Fatalf("err=%v", err)
	}
}

func TestStoreCancelLeaseReleaseWithAnUnknownFenceFails(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	l := NewStoreCancelLease(e.st)
	if err := l.Release(t.Context(), pk, store.Fence{Owner: "x", Epoch: 1}); err == nil {
		t.Fatal("releasing a turn that was never taken must fail")
	}
}
