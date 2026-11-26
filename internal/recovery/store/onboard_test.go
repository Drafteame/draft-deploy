package store

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func TestReserveOnboardCreatesReservedState(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	res, info, err := s.ReserveOnboard(t.Context(), testPK, "exec-1", "4821/1")
	if err != nil {
		t.Fatalf("ReserveOnboard: %v", err)
	}
	if res.Owner != "exec-1" || res.Epoch != 1 || info.Items != 1 {
		t.Fatalf("res %+v info %+v", res, info)
	}
	st := mustGetState(t, s)
	if st.Availability != model.AvailabilityBusy || st.Generation != 0 || st.ActiveOperationID != OnboardOpID ||
		st.LeaseOwner != "exec-1" || st.LeaseEpoch != 1 || st.LeaseRunID != "4821/1" || st.LeaseExpiresAt <= s.NowMillis() {
		t.Fatalf("STATE = %+v", st)
	}
}

func TestReserveOnboardLoserGetsConditionFailedWithWinnersState(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	if _, _, err := s.ReserveOnboard(t.Context(), testPK, "exec-1", "1/1"); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.ReserveOnboard(t.Context(), testPK, "exec-2", "2/1")
	var cf *ConditionFailedError
	if !errors.Is(err, ErrConditionFailed) || !errors.As(err, &cf) {
		t.Fatalf("err = %v, want ErrConditionFailed", err)
	}
	var st model.State
	if err := cf.Decode(&st); err != nil || st.LeaseOwner != "exec-1" {
		t.Fatalf("current = %+v %v", st, err)
	}
}

func TestReserveOnboardRetryOfAppliedWriteIsOwn(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	w, _, err := s.ReserveOnboardWrite(testPK, "exec-1", "1/1")
	if err != nil {
		t.Fatal(err)
	}
	mustDo(t, s, w)
	info, err := s.DoInfo(t.Context(), w) // the same Write again: a lost response
	if err != nil || !info.OwnReplay {
		t.Fatalf("replay: %+v %v, want an own write", info, err)
	}
}

func TestReserveOnboardRejectsEmptyOwner(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	if _, _, err := s.ReserveOnboard(t.Context(), testPK, "", "1/1"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	if fake.Len() != 0 {
		t.Fatal("nothing must be written")
	}
}

func TestFinishOnboardWritesOpAndReleasesStateAtomically(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	res, _, err := s.ReserveOnboard(t.Context(), testPK, "exec-1", "1/1")
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.FinishOnboard(t.Context(), testPK, res, "s3://b/baselines/svc/dev/1.json", "abc123", "s3://b/baselines/svc/dev/1.json")
	if err != nil || info.Items != 2 {
		t.Fatalf("FinishOnboard: %+v %v", info, err)
	}
	st := mustGetState(t, s)
	if st.Availability != model.AvailabilityAvailable || st.Generation != model.OnboardGeneration || st.BaselineRef == "" || st.BaselineSHA256 != "abc123" ||
		st.LeaseOwner != "" || st.ActiveOperationID != "" || st.LeaseRunID != "" || st.LeaseEpoch != 1 {
		t.Fatalf("STATE = %+v", st)
	}
	op := mustGetOp(t, s, OnboardOpID)
	if op.Kind != model.OpKindOnboard || op.Status != model.OpAdopted || op.BaseGeneration != model.OnboardGeneration || op.ClosedGeneration != model.OnboardGeneration || op.Revision != 1 || op.ObservedRef == "" {
		t.Fatalf("op-0 = %+v", op)
	}
	// A replay of the same transaction (lost response) is recognised as ours.
	info, err = s.FinishOnboard(t.Context(), testPK, res, "s3://b/baselines/svc/dev/1.json", "abc123", "s3://b/baselines/svc/dev/1.json")
	if err != nil || !info.OwnReplay {
		t.Fatalf("replay: %+v %v", info, err)
	}
}

// If the reservation is not ours any more, nothing changes: no OP#op-0 and the
// STATE stays as it is (all or nothing).
func TestFinishOnboardWithWrongFenceChangesNothing(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	if _, _, err := s.ReserveOnboard(t.Context(), testPK, "exec-1", "1/1"); err != nil {
		t.Fatal(err)
	}
	before := fake.Len()
	_, err := s.FinishOnboard(t.Context(), testPK, OnboardReservation{Owner: "exec-2", Epoch: 1}, "s3://b/1.json", "abc", "s3://b/1.json")
	if !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if fake.Len() != before {
		t.Fatal("a canceled transaction must not write rows")
	}
	if st := mustGetState(t, s); st.Availability != model.AvailabilityBusy || st.Generation != 0 {
		t.Fatalf("STATE changed: %+v", st)
	}
	if _, err := s.GetOp(t.Context(), testPK, OnboardOpID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("op-0 must not exist: %v", err)
	}
}
