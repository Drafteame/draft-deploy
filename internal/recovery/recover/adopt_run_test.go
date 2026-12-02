package recover

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// A BLOCKED service: the command takes the lease through takeover (GitHub says
// the blocked run ended) and then adopts: TAKEOVER and ADOPT steps, ADOPTED.
func TestRunAdoptTakesOverABlockedServiceAndAdopts(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	res, err := RunAdopt(t.Context(), f.runDeps(), f.request())
	if err != nil {
		t.Fatal(err)
	}
	if res.OperationID != testOpID || res.Generation != adoptBaseGen+1 || res.Free {
		t.Fatalf("result %+v", res)
	}
	steps := f.steps(testOpID)
	if len(steps) != 3 || steps[1].Kind != model.StepTakeover || steps[1].PreviousOwner != f.old.Owner ||
		steps[1].ConfirmedBy != "run 4821/1 completed" || steps[2].Kind != model.StepAdopt || steps[2].Actor != adoptActorS {
		t.Fatalf("steps %+v", steps)
	}
	if st := f.state(); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" {
		t.Fatalf("STATE %+v", st)
	}
	if op := f.op(testOpID); op.Status != model.OpAdopted || op.AdoptReason != adoptWhy {
		t.Fatalf("OP %+v", op)
	}
}

// Rule: someone else's service is not adopted. A live lease, a run GitHub says is
// still going, or an answer GitHub cannot give: nothing is written.
func TestRunAdoptRefusesWhenTheServiceIsNotOurs(t *testing.T) {
	t.Parallel()
	t.Run("the lease has not expired", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		f.clock.t = time.UnixMilli(1_700_000_000_000).Add(time.Second)
		f.db.writes.Store(0)
		if _, err := RunAdopt(t.Context(), f.runDeps(), f.request()); !errors.Is(err, ErrLeaseNotExpired) {
			t.Fatalf("err=%v", err)
		}
		if f.gh.status.Load() != 0 || f.db.writes.Load() != 0 || f.aws.callCount() != 0 {
			t.Fatal("GitHub asked, something written or AWS observed")
		}
	})
	t.Run("the blocked run is still running", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		f.gh.SetRun(takeoverRepo, 4821, 1, awsapi.RunInProgress)
		f.gh.SetCancelCompletes(false)
		f.db.writes.Store(0)
		if _, err := RunAdopt(t.Context(), f.runDeps(), f.request()); !errors.Is(err, ErrRunStillActive) {
			t.Fatalf("err=%v", err)
		}
		if f.db.writes.Load() != 0 || f.aws.callCount() != 0 || f.nextBaselineStored() {
			t.Fatal("something was applied")
		}
	})
	t.Run("GitHub cannot answer", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		f.gh.SetError(errors.New("github is down"))
		f.db.writes.Store(0)
		if _, err := RunAdopt(t.Context(), f.runDeps(), f.request()); !errors.Is(err, ErrCannotConfirm) {
			t.Fatalf("err=%v", err)
		}
		if f.db.writes.Load() != 0 || f.aws.callCount() != 0 {
			t.Fatal("something was applied")
		}
	})
	t.Run("a deploy that runs holds it", func(t *testing.T) {
		f := newAdoptFixture(t, false)
		l, err := f.st.Acquire(t.Context(), testPK, f.owner("exec-5"), adoptBaseGen, testOpID)
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Transact(t.Context(), store.Create(model.Op{Key: model.Key{PK: testPK, SK: model.OpSK(testOpID)}, Kind: model.OpKindDeploy,
			Status: model.OpRunning, Direction: model.DirectionForward, Revision: 1, BaseGeneration: adoptBaseGen})); err != nil {
			t.Fatal(err)
		}
		f.db.writes.Store(0)
		var busy *AdoptBusyError
		if _, err := RunAdopt(t.Context(), f.runDeps(), f.request()); !errors.Is(err, ErrAdoptBusy) || !errors.As(err, &busy) || busy.OpID != testOpID {
			t.Fatalf("err=%v", err)
		}
		if f.db.writes.Load() != 0 || f.aws.callCount() != 0 {
			t.Fatal("something was applied")
		}
	})
	t.Run("the service has no state", func(t *testing.T) {
		f := newAdoptFixture(t, false)
		r := f.request()
		r.PK = "SERVICE#1#r#nope#dev"
		if _, err := RunAdopt(t.Context(), f.runDeps(), r); !errors.Is(err, ErrNotAdoptable) {
			t.Fatalf("err=%v", err)
		}
	})
}

// Rule: FAILED is final (contract-12). An explicit request for it, an interrupted
// onboarding or a missing reason are refused before the lease: no TAKEOVER step.
func TestRunAdoptRefusesBeforeTakingTheLease(t *testing.T) {
	t.Parallel()
	t.Run("FAILED operation", func(t *testing.T) {
		f := newAdoptFixture(t, false)
		failed := model.Op{Key: model.Key{PK: testPK, SK: model.OpSK("op-failed")}, Kind: model.OpKindDeploy, Status: model.OpFailed,
			Phase: model.PhaseDone, Direction: model.DirectionForward, Revision: 2, BaseGeneration: adoptBaseGen,
			FailReason: model.FailVerifiedNotApplied, FailedStep: 3}
		if err := f.st.Do(t.Context(), store.Create(failed)); err != nil {
			t.Fatal(err)
		}
		f.db.writes.Store(0)
		r := f.request()
		r.OpID = "op-failed"
		if _, err := RunAdopt(t.Context(), f.runDeps(), r); !errors.Is(err, ErrNotAdoptable) || !strings.Contains(err.Error(), "FAILED") {
			t.Fatalf("err=%v", err)
		}
		f.untouched(t, model.AvailabilityAvailable)
		if f.gh.status.Load() != 0 || f.aws.callCount() != 0 {
			t.Fatal("GitHub or AWS was asked")
		}
	})
	t.Run("interrupted onboarding", func(t *testing.T) {
		f := newAdoptFixture(t, false)
		l, err := f.st.Acquire(t.Context(), testPK, f.owner("exec-5"), adoptBaseGen, "op-0")
		if err != nil {
			t.Fatal(err)
		}
		if err := l.TransactState(t.Context(), []store.Change{store.Set("availability", model.AvailabilityBlocked)}, nil); err != nil {
			t.Fatal(err)
		}
		f.clock.Advance(store.LeaseDuration + time.Second)
		f.db.writes.Store(0)
		if _, err := RunAdopt(t.Context(), f.runDeps(), f.request()); !errors.Is(err, ErrNotAdoptable) || !strings.Contains(err.Error(), "resume") {
			t.Fatalf("err=%v", err)
		}
		if f.db.writes.Load() != 0 || f.gh.status.Load() != 0 {
			t.Fatal("a takeover was attempted")
		}
	})
	t.Run("no reason", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		d := f.runDeps()
		d.Store = forbidStore{AdoptStore: f.st, t: t}
		r := f.request()
		r.Reason = ""
		if _, err := RunAdopt(t.Context(), d, r); !errors.Is(err, ErrAdoptInput) {
			t.Fatalf("err=%v", err)
		}
		if f.db.calls.Load() != 0 || f.gh.status.Load() != 0 {
			t.Fatal("the request reached DynamoDB or GitHub")
		}
	})
	t.Run("no actor", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		r := f.request()
		r.Actor = ""
		f.db.calls.Store(0)
		if _, err := RunAdopt(t.Context(), f.runDeps(), r); !errors.Is(err, ErrAdoptInput) || f.db.writes.Load() != 0 {
			t.Fatalf("err=%v", err)
		}
	})
}

// An AVAILABLE service (an emergency change by hand, drift nobody deployed over):
// adopt opens an ADOPT operation of its own, adopts and closes it ADOPTED.
func TestRunAdoptFreeServiceOpensItsOwnAdoptOperation(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, false)
	res, err := RunAdopt(t.Context(), f.runDeps(), f.request())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Free || res.Generation != adoptBaseGen+1 || !strings.HasPrefix(res.OperationID, "op-") {
		t.Fatalf("result %+v", res)
	}
	op := f.op(res.OperationID)
	if op.Kind != model.OpKindAdopt || op.Status != model.OpAdopted || op.AdoptActor != adoptActorS || op.AdoptReason != adoptWhy ||
		op.BaseGeneration != adoptBaseGen || op.ClosedGeneration != adoptBaseGen+1 {
		t.Fatalf("OP %+v", op)
	}
	if st := f.state(); st.Availability != model.AvailabilityAvailable || st.Generation != adoptBaseGen+1 || st.ActiveOperationID != "" || st.LeaseOwner != "" {
		t.Fatalf("STATE %+v", st)
	}
	steps := f.steps(res.OperationID)
	if len(steps) != 1 || steps[0].Kind != model.StepAdopt {
		t.Fatalf("steps %+v", steps)
	}
}

// If the free adoption cannot finish, the service is given back: AVAILABLE, same
// generation, the ADOPT operation CANCELLED, no baseline.
func TestRunAdoptFreeServiceIsGivenBackWhenItFails(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, false)
	boom := errors.New("lambda is down")
	f.aws.err = boom
	d := f.runDeps()
	capt := &capAcquire{AdoptStore: f.st}
	d.Store = capt
	if _, err := RunAdopt(t.Context(), d, f.request()); !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
	st := f.state()
	if st.Availability != model.AvailabilityAvailable || st.Generation != adoptBaseGen || st.ActiveOperationID != "" || st.LeaseOwner != "" || f.nextBaselineStored() {
		t.Fatalf("STATE %+v", st)
	}
	if op := f.op(capt.opID); op.Kind != model.OpKindAdopt || op.Status != model.OpCancelled || op.Phase != model.PhaseDone || op.AdoptActor != "" {
		t.Fatalf("OP %+v", op)
	}
	// And the service can be reserved again right away.
	if _, err := f.st.Acquire(t.Context(), testPK, f.owner("exec-7"), adoptBaseGen, "op-next"); err != nil {
		t.Fatalf("the service was not given back: %v", err)
	}
}

// capAcquire records the id of the operation a reservation names.
type capAcquire struct {
	AdoptStore
	opID string
}

func (c *capAcquire) AcquireWrite(seen model.State, owner store.Owner, base int64, opID string) (store.Write, *store.Lease, error) {
	c.opID = opID
	return c.AdoptStore.AcquireWrite(seen, owner, base, opID)
}

// Two simultaneous adoptions of a free service: only the one that reserves wins;
// the other is told the service is held.
func TestRunAdoptFreeServiceOnlyOneReserves(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, false)
	d := f.runDeps()
	d.Store = &hookTx{AdoptStore: f.st, hook: func() {
		if _, err := f.st.Acquire(context.Background(), testPK, f.owner("exec-rival"), adoptBaseGen, "op-rival"); err != nil {
			t.Error(err)
		}
	}}
	var busy *AdoptBusyError
	if _, err := RunAdopt(t.Context(), d, f.request()); !errors.Is(err, ErrAdoptBusy) || !errors.As(err, &busy) || busy.OpID != "op-rival" {
		t.Fatalf("err=%v", err)
	}
	if f.aws.callCount() != 0 || f.nextBaselineStored() {
		t.Fatal("the loser observed AWS or wrote a baseline")
	}
}

// A BLOCKED service needs GitHub to confirm the blocked run ended: without a token
// the command refuses instead of taking the lease blind.
func TestRunAdoptBlockedServiceNeedsGitHub(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	d := f.runDeps()
	d.GitHub = nil
	f.db.writes.Store(0)
	if _, err := RunAdopt(t.Context(), d, f.request()); !errors.Is(err, ErrAdoptInput) || !strings.Contains(err.Error(), "GitHub") {
		t.Fatalf("err=%v", err)
	}
	if f.db.writes.Load() != 0 || f.aws.callCount() != 0 {
		t.Fatal("something was applied")
	}
}
