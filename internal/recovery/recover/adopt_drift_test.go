package recover

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

func (f *adoptFixture) driftRequest() AdoptDriftRequest {
	return AdoptDriftRequest{
		PK: testPK, Service: adoptSvc, Stage: adoptStage, Alias: adoptAlias, Actor: adoptActorS, Reason: adoptWhy,
		RequestHash: store.RequestHash("req-1"), Owner: f.owner("exec-2"),
	}
}

// `deploy --adopt-drift` without a reason (or without the actor) is rejected
// before anything is read.
func TestAdoptDriftWithoutReasonIsRejected(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, false)
	d := f.deps
	d.Store = forbidStore{AdoptStore: f.st, t: t}
	for name, mutate := range map[string]func(*AdoptDriftRequest){
		"no reason": func(r *AdoptDriftRequest) { r.Reason = "" },
		"no actor":  func(r *AdoptDriftRequest) { r.Actor = "" },
	} {
		t.Run(name, func(t *testing.T) {
			r := f.driftRequest()
			mutate(&r)
			if _, err := AdoptDrift(t.Context(), d, r); !errors.Is(err, ErrAdoptInput) {
				t.Fatalf("err=%v", err)
			}
			if f.db.calls.Load() != 0 || f.aws.callCount() != 0 {
				t.Fatal("something was read")
			}
		})
	}
}

// With a reason and drift on a free service: it adopts (own ADOPT operation, signed,
// generation+1, baseline = AWS) and leaves the service free for the deploy.
func TestAdoptDriftAdoptsWhatAWSHasOnAFreeService(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, false)
	res, err := AdoptDrift(t.Context(), f.deps, f.driftRequest())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Adopted || res.Generation != adoptBaseGen+1 || !res.Free {
		t.Fatalf("result %+v", res)
	}
	op := f.op(res.OperationID)
	if op.Kind != model.OpKindAdopt || op.Status != model.OpAdopted || op.AdoptActor != adoptActorS || op.AdoptReason != adoptWhy {
		t.Fatalf("OP %+v", op)
	}
	st := f.state()
	if st.Availability != model.AvailabilityAvailable || st.Generation != adoptBaseGen+1 || st.BaselineSHA256 != res.Baseline.SHA256 {
		t.Fatalf("STATE %+v", st)
	}
	// The deploy that follows reserves at the new generation.
	if _, err := f.st.Acquire(t.Context(), testPK, f.owner("exec-deploy"), adoptBaseGen+1, "op-deploy"); err != nil {
		t.Fatalf("the service is not free for the deploy: %v", err)
	}
}

// Without drift there is nothing to adopt: the service is given back untouched and
// the deploy goes on.
func TestAdoptDriftWithNoDriftAdoptsNothing(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, false)
	f.aws.snap = cloneSnap(f.base) // AWS equals the baseline
	capt := &capAcquire{AdoptStore: f.st}
	d := f.deps
	d.Store = capt
	res, err := AdoptDrift(t.Context(), d, f.driftRequest())
	if err != nil {
		t.Fatal(err)
	}
	if res.Adopted || !strings.Contains(res.Reason, "no drift") {
		t.Fatalf("result %+v", res)
	}
	st := f.state()
	if st.Generation != adoptBaseGen || st.BaselineRef != f.baseRef.URI || st.Availability != model.AvailabilityAvailable || st.LeaseOwner != "" || f.nextBaselineStored() {
		t.Fatalf("STATE %+v", st)
	}
	if op := f.op(capt.opID); op.Status != model.OpCancelled || op.AdoptActor != "" {
		t.Fatalf("OP %+v", op)
	}
}

// A re-run of the same request id, a service that is not onboarded: nothing to
// adopt, no write. A blocked or busy service is refused: close that deploy first.
func TestAdoptDriftWhenThereIsNothingOrNobodyToAdopt(t *testing.T) {
	t.Parallel()
	t.Run("re-run of a request that has an operation", func(t *testing.T) {
		f := newAdoptFixture(t, false)
		prev := model.Op{Key: model.Key{PK: testPK, SK: model.OpSK("op-prev")}, Kind: model.OpKindDeploy, Status: model.OpSucceeded,
			Phase: model.PhaseDone, Direction: model.DirectionForward, Revision: 2, BaseGeneration: 2, ClosedGeneration: 3}
		if err := f.st.Transact(t.Context(), store.Create(prev), store.CreateRequestWrite(testPK, store.RequestHash("req-1"), "op-prev")); err != nil {
			t.Fatal(err)
		}
		f.db.writes.Store(0)
		res, err := AdoptDrift(t.Context(), f.deps, f.driftRequest())
		if err != nil || res.Adopted || !strings.Contains(res.Reason, "re-run") {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		f.untouched(t, model.AvailabilityAvailable)
		if f.aws.callCount() != 0 {
			t.Fatal("AWS was observed")
		}
	})
	t.Run("not onboarded", func(t *testing.T) {
		f := newAdoptFixture(t, false)
		r := f.driftRequest()
		r.PK = "SERVICE#1#r#new#dev"
		res, err := AdoptDrift(t.Context(), f.deps, r)
		if err != nil || res.Adopted || f.db.writes.Load() != 0 {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
	t.Run("blocked by a previous deploy", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		f.db.writes.Store(0)
		if _, err := AdoptDrift(t.Context(), f.deps, f.driftRequest()); !errors.Is(err, ErrNotAdoptable) || !strings.Contains(err.Error(), "rollback") {
			t.Fatalf("err=%v", err)
		}
		f.untouchedBy(t, model.AvailabilityBlocked)
		if f.aws.callCount() != 0 {
			t.Fatal("AWS was observed")
		}
	})
	t.Run("busy", func(t *testing.T) {
		f := newAdoptFixture(t, false)
		if _, err := f.st.Acquire(t.Context(), testPK, f.owner("exec-5"), adoptBaseGen, "op-live"); err != nil {
			t.Fatal(err)
		}
		f.db.writes.Store(0)
		if _, err := AdoptDrift(t.Context(), f.deps, f.driftRequest()); !errors.Is(err, ErrAdoptBusy) {
			t.Fatalf("err=%v", err)
		}
		if f.db.writes.Load() != 0 || f.aws.callCount() != 0 {
			t.Fatal("something was applied")
		}
	})
}
