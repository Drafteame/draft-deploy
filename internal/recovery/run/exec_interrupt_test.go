package run

import (
	"context"
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	rcv "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// interruptedSession runs a deploy whose preflight of the new version cancels the work context with a
// plain context.Canceled, as SIGINT does through signal.NotifyContext. failStep makes the call fail too (the
// step was in flight when the signal arrived).
func interruptedSession(t *testing.T, failStep bool) (*env, *Result, error, model.State) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	held := s.Lease.Epoch
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		s.cancel(context.Canceled)
		if failStep {
			return fakes.InvokeResult{}, errors.New("connection reset by peer")
		}
		return fakes.InvokeResult{}, nil
	})
	res, err := s.Execute()
	st, gerr := e.store.GetState(t.Context(), rPK)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if st.LeaseEpoch != held {
		t.Fatalf("epoch moved from %d to %d", held, st.LeaseEpoch)
	}
	return e, res, err, st
}

// A signal that lands between steps (the last step is closed, the next one has not started) ends the run
// interrupted: the operation stays RUNNING, the reservation is let go and the AWS side is not touched again.
func TestCleanInterruptReleasesTheReservationAndKeepsTheOperationRunning(t *testing.T) {
	e, res, err, st := interruptedSession(t, false)
	var be *BlockedError
	if err == nil || errors.As(err, &be) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want an interruption that is not a block", err)
	}
	if st.LeaseOwner != "" || st.LeaseRunID != "" || st.LeaseExpiresAt != 0 {
		t.Fatalf("the reservation was not released: %+v", st)
	}
	if st.Availability != model.AvailabilityBusy || st.ActiveOperationID != res.OpID {
		t.Fatalf("state = %+v, want BUSY on %s", st, res.OpID)
	}
	op, _ := e.store.GetOp(t.Context(), rPK, res.OpID)
	if op.Status != model.OpRunning || op.Direction != model.DirectionForward {
		t.Fatalf("op = %s/%s, want RUNNING/FORWARD", op.Status, op.Direction)
	}
	if e.lam.CallCount("UpdateAlias") != 0 {
		t.Fatal("the alias was moved after the interrupt")
	}
	rep := reportOfError(err, res, "")
	if rep.Result != "IN_PROGRESS" || rep.ExitCode != ExitInProgress || rep.OperationID != res.OpID {
		t.Fatalf("report = %+v", rep)
	}
	if id, _ := ClassifyOutcome(err, rep, "svc", "dev"); id != outcome.Interrupted {
		t.Fatalf("outcome = %s, want interrupted", id)
	}

	// A resume or rollback takes the reservation at once: no lease to wait for, no GitHub to ask.
	owner, oerr := store.NewOwner(9001, 1, "next")
	if oerr != nil {
		t.Fatal(oerr)
	}
	got, terr := rcv.Takeover(t.Context(), e.store, nil, rcv.TakeoverInput{PK: rPK, Repo: "Drafteame/api", Owner: owner})
	if terr != nil {
		t.Fatalf("takeover after the release: %v", terr)
	}
	if got.Lease == nil || got.OpID != res.OpID || got.PreviousOwner != "" {
		t.Fatalf("takeover = %+v", got)
	}
	after, _ := e.store.GetState(t.Context(), rPK)
	if after.LeaseOwner != owner.Name || after.LeaseEpoch != st.LeaseEpoch+1 || after.ActiveOperationID != res.OpID {
		t.Fatalf("state after takeover = %+v", after)
	}
}

// The signal lands while a step is in flight: its result is not known, so the reservation is NOT released.
// The operation blocks as before and the lease runs out on its own.
func TestInterruptMidStepDoesNotReleaseTheReservation(t *testing.T) {
	_, res, err, st := interruptedSession(t, true)
	var be *BlockedError
	if !errors.As(err, &be) {
		t.Fatalf("err = %v, want the operation blocked", err)
	}
	if st.LeaseOwner == "" || st.LeaseExpiresAt == 0 {
		t.Fatalf("the reservation was released in the middle of a step: %+v", st)
	}
	if st.Availability != model.AvailabilityBlocked || res.Status != model.OpBlocked {
		t.Fatalf("state %+v result %+v", st, res)
	}
}

// An interrupt with an INTENT open in the ledger (a write in flight) is not clean either.
func TestInterruptWithAnOpenIntentDoesNotRelease(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	// The process was stopped in the middle of the preflight: a panic stands for it, the step stays INTENT.
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		panic("process killed")
	})
	func() {
		defer func() { _ = recover() }()
		_, _ = s.Execute()
	}()
	rows := e.steps(t, s.Op.SK[len("OP#"):])
	if last := rows[len(rows)-1]; last.Status != model.StepIntent {
		t.Fatalf("ledger tail = %+v", last)
	}
	s.cancel(context.Canceled)
	x := newExecutor(s)
	if _, ok, _ := x.yieldOnInterrupt(context.Canceled); ok {
		t.Fatal("released with a step in INTENT")
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	if st.LeaseOwner == "" {
		t.Fatalf("state = %+v", st)
	}
}
