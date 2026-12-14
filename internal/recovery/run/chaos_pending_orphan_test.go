package run

// T1k extra (CH-11 family, outside the region file): what each command does with an ORPHAN PENDING
// operation. The state is the one an outage leaves when it hits right after the deploy reserved the
// service and before it wrote anything else: STATE BUSY under a lease, OP in PENDING (phase OBSERVING),
// and NO step in the ledger, not even a RUNNING one. The process is gone (its lease expires by itself).
//
// The contract of each command over it:
//   - status shows it (BUSY, the operation, PENDING, the reservation and when it expires), and writes nothing.
//   - while the reservation is alive no other command touches it: deploy, resume, takeover and rollback are told
//     the service is busy and write nothing, adopt refuses (a service that is not BLOCKED is not adopted).
//   - takeover, once the lease expired and GitHub says the run ended, takes the turn: epoch + 1, one TAKEOVER step,
//     the operation in phase RECONCILING, nothing sent to AWS.
//   - resume replans from scratch (there is nothing to reconcile) and finishes the SAME operation as the deploy
//     that never died.
//   - rollback closes it ROLLED_BACK (nothing was touched, so the traffic stays where it was) and frees the service.

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
)

// cpoOrphan leaves the orphan PENDING operation. With alive the reservation has NOT expired; otherwise the
// process died and the clock moved past it. It returns the environment, the package hash and the operation.
func cpoOrphan(t *testing.T, alive bool) (e *env, hash, opID string) {
	t.Helper()
	e, hash = clmService(t)
	s, err := Run(t.Context(), e.execDeps(), withRequest(e.execInput(hash, "x1"), "req-1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	opID = s.r.opID
	if alive {
		s.Finish(nil) // nobody renews it, but the reservation has not expired
	} else {
		e.die(s)
	}
	// The scenario has teeth: this is the state of an outage before the first step.
	if op := e.op(t, opID); op.Status != model.OpPending || len(e.steps(t, opID)) != 0 {
		t.Fatalf("setup: OP = %+v with %d steps, want PENDING with an empty ledger", op, len(e.steps(t, opID)))
	}
	if st := e.state(t); st.Availability != model.AvailabilityBusy || st.ActiveOperationID != opID || st.LeaseOwner == "" {
		t.Fatalf("setup: STATE = %+v, want BUSY on the operation under a lease", st)
	}
	return e, hash, opID
}

func (e *env) cpoStatus(t *testing.T) string {
	t.Helper()
	st, err := recover.NewStatusReader(e.store, nil, rTable, e.clk.Now).Service(t.Context(), recover.StatusRequest{Account: rAccount, Region: rRegion, Service: rService, Stage: rStage})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var out bytes.Buffer
	if err := st.WriteText(&out, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// status shows the orphan, alive or expired, and writes nothing.
func TestChaos_PendingOrphan_StatusShowsItAndWritesNothing(t *testing.T) {
	for name, alive := range map[string]bool{"reservation alive": true, "reservation expired": false} {
		t.Run(name, func(t *testing.T) {
			e, _, opID := cpoOrphan(t, alive)
			rows, mut, before := e.ddb.Len(), e.mutations(), e.state(t)

			got := e.cpoStatus(t)

			for _, want := range []string{"Availability: BUSY", opID, "PENDING", "Reservation:", "4821/1"} {
				if !strings.Contains(got, want) {
					t.Fatalf("status does not show %q:\n%s", want, got)
				}
			}
			if alive == strings.Contains(got, "expired at") {
				t.Fatalf("status says the reservation is expired = %v, want %v:\n%s", !alive, alive, got)
			}
			if e.ddb.Len() != rows || e.state(t) != before {
				t.Fatalf("status wrote: %d -> %d rows, STATE %+v -> %+v", rows, e.ddb.Len(), before, e.state(t))
			}
			e.requireNoWrite(t, mut, "status")
		})
	}
}

// While the reservation is alive no other command touches the orphan.
func TestChaos_PendingOrphan_OtherCommandsWhileTheReservationIsAliveAreBusyAndWriteNothing(t *testing.T) {
	e, h, opID := cpoOrphan(t, true)
	rows, mut, before := e.ddb.Len(), e.mutations(), e.state(t)

	if s, err := Run(t.Context(), e.execDeps(), withRequest(e.execInput(h, "x2"), "req-2")); !errors.Is(err, ErrBusy) {
		if s != nil {
			s.Finish(nil)
		}
		t.Fatalf("second deploy: %v, want ErrBusy", err)
	}
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if !errors.Is(err, recover.ErrLeaseNotExpired) || rep.Result != "BUSY" || rep.ExitCode != ExitBusy {
		t.Fatalf("resume: %v, %+v, want BUSY (ErrLeaseNotExpired)", err, rep)
	}
	if _, err := recover.Takeover(t.Context(), e.store, e.cdlGitHub(), recover.TakeoverInput{PK: rPK, Repo: resumeRepo, Owner: resumeOwner(t), Sleep: e.clk.Sleep}); !errors.Is(err, recover.ErrLeaseNotExpired) {
		t.Fatalf("takeover: %v, want ErrLeaseNotExpired", err)
	}
	if _, err := recover.Rollback(t.Context(), e.cdlRollbackDeps(e.cdlGitHub()), e.cdlRollbackInput(false)); !errors.Is(err, recover.ErrRollbackBusy) || !errors.Is(err, recover.ErrLeaseNotExpired) {
		t.Fatalf("rollback: %v, want ErrRollbackBusy (ErrLeaseNotExpired)", err)
	}
	if _, err := e.cdlAdopt(t); err == nil {
		t.Fatal("adopt of an operation that is not BLOCKED was accepted")
	}

	if e.ddb.Len() != rows || e.state(t) != before {
		t.Fatalf("a command wrote: %d -> %d rows, STATE %+v -> %+v", rows, e.ddb.Len(), before, e.state(t))
	}
	e.requireNoWrite(t, mut, "the commands of a busy service")
	if op := e.op(t, opID); op.Status != model.OpPending || len(e.steps(t, opID)) != 0 {
		t.Fatalf("OP = %+v with %d steps: the orphan changed", op, len(e.steps(t, opID)))
	}
}

// Once the process is gone and the lease expired, a deploy is still told the service is busy (it does not steal
// a reservation: only takeover and resume do), and adopt refuses: a PENDING operation is not BLOCKED.
func TestChaos_PendingOrphan_ExpiredReservationIsNotStolenByADeployOrAdopt(t *testing.T) {
	e, h, opID := cpoOrphan(t, false)
	rows, mut, before := e.ddb.Len(), e.mutations(), e.state(t)

	if s, err := Run(t.Context(), e.execDeps(), withRequest(e.execInput(h, "x2"), "req-2")); !errors.Is(err, ErrBusy) {
		if s != nil {
			s.Finish(nil)
		}
		t.Fatalf("deploy over the orphan: %v, want ErrBusy", err)
	}
	if _, err := e.cdlAdopt(t); err == nil {
		t.Fatal("adopt over an orphan PENDING operation was accepted")
	}

	if e.ddb.Len() != rows || e.state(t) != before {
		t.Fatalf("a command wrote: %d -> %d rows, STATE %+v -> %+v", rows, e.ddb.Len(), before, e.state(t))
	}
	e.requireNoWrite(t, mut, "a deploy or an adopt over the orphan")
	if op := e.op(t, opID); op.Status != model.OpPending {
		t.Fatalf("OP = %+v, want it untouched", op)
	}
}

// takeover after the lease expired works: epoch + 1, one TAKEOVER step, phase RECONCILING, AWS untouched. The
// operation stays PENDING and the service BUSY (the new owner decides what to do next).
func TestChaos_PendingOrphan_TakeoverAfterTheLeaseExpiredTakesTheTurnAndTouchesNothing(t *testing.T) {
	e, h, opID := cpoOrphan(t, false)
	mut := e.mutations()

	res, err := recover.Takeover(t.Context(), e.store, e.cdlGitHub(), recover.TakeoverInput{PK: rPK, Repo: resumeRepo, Owner: resumeOwner(t), Sleep: e.clk.Sleep})

	if err != nil || res.Lease == nil || res.Lease.Epoch != 2 || res.OpID != opID || res.Replayed || res.PreviousRunID != "4821/1" {
		t.Fatalf("takeover = %+v, %v, want epoch 2 over %s from run 4821/1", res, err, opID)
	}
	e.requireNoWrite(t, mut, "takeover")
	rows := e.steps(t, opID)
	if len(rows) != 1 || rows[0].Kind != model.StepTakeover || rows[0].Status != model.StepConfirmed || rows[0].LeaseEpoch != 2 {
		t.Fatalf("ledger = %+v, want exactly the TAKEOVER step under epoch 2", rows)
	}
	if op := e.op(t, opID); op.Status != model.OpPending || op.Phase != model.PhaseReconciling {
		t.Fatalf("OP = %+v, want PENDING in phase RECONCILING", op)
	}
	if st := e.state(t); st.Availability != model.AvailabilityBusy || st.ActiveOperationID != opID || st.LeaseEpoch != 2 || st.Generation != 1 {
		t.Fatalf("STATE = %+v, want BUSY on the operation at epoch 2, generation 1", st)
	}

	// The same process then resumes (its takeover is replayed, not repeated) and finishes the operation.
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if err != nil || rep.Result != string(model.OpSucceeded) || rep.OperationID != opID {
		t.Fatalf("resume after the takeover: %v, %+v", err, rep)
	}
	takeovers := 0
	for _, r := range e.steps(t, opID) {
		if r.Kind == model.StepTakeover {
			takeovers++
		}
	}
	if takeovers != 1 {
		t.Fatalf("%d TAKEOVER steps, want 1", takeovers)
	}
}

// resume recovers the orphan by replanning from scratch: the same operation ends SUCCEEDED and the deploy is
// what the one that never died leaves (traffic, versions, STATE, baseline).
func TestChaos_PendingOrphan_ResumeReplansFromScratchAndEndsAsTheControl(t *testing.T) {
	want, _ := clmControl(t, clmService)
	e, h, opID := cpoOrphan(t, false)

	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)

	if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK || rep.OperationID != opID {
		t.Fatalf("resume: %v, %+v", err, rep)
	}
	got := e.clmShape(t, rep)
	rows := e.steps(t, opID)
	if len(rows) < 2 || rows[0].Kind != model.StepTakeover {
		t.Fatalf("ledger = %v, want the TAKEOVER first and then the whole plan", stepKinds(rows))
	}
	// Everything after the TAKEOVER is the ledger of the deploy that never died.
	if !equalStrings(got.steps[1:], want.steps) {
		t.Fatalf("steps after the takeover = %v\nwant (the uncut deploy) %v", got.steps[1:], want.steps)
	}
	got.steps, want.steps = nil, nil
	got.require(t, "an orphan PENDING operation resumed", want)
	if op := e.op(t, opID); op.Status != model.OpSucceeded || op.ClosedGeneration != 2 {
		t.Fatalf("OP = %+v, want SUCCEEDED at generation 2", op)
	}
}

// rollback of the orphan after the lease expired: nothing was touched, so the traffic stays on the version it
// had, the operation closes ROLLED_BACK and the service is free (generation + 1: the close always writes one).
func TestChaos_PendingOrphan_RollbackClosesItWithoutTouchingTraffic(t *testing.T) {
	e, _, opID := cpoOrphan(t, false)
	mut := e.mutations()

	res, err := recover.Rollback(t.Context(), e.cdlRollbackDeps(e.cdlGitHub()), e.cdlRollbackInput(false))

	if err != nil || res.Status != model.OpRolledBack || res.OpID != opID {
		t.Fatalf("rollback: %v, %+v", err, res)
	}
	e.requireNoWrite(t, mut, "rollback of an operation that touched nothing")
	e.clmServes(t, "1")
	if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Generation != 2 {
		t.Fatalf("STATE = %+v, want the service free at generation 2", st)
	}
	if op := e.op(t, opID); op.Status != model.OpRolledBack {
		t.Fatalf("OP = %+v", op)
	}
}
