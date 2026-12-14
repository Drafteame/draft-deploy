package store

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func noopInput() NoopInput {
	return NoopInput{PK: testPK, OpID: "op-X", OpRevision: 3, Fence: Fence{Owner: closeOwner, Epoch: closeEpoch}, BaseGeneration: closeGen, FromStatus: model.OpRunning}
}

// The NOOP close releases the lease and ends the OP NOOP; generation, baseline and closedGeneration stay as they were.
func TestCloseNoopReleasesWithoutRaisingGeneration(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	rows := fake.Len()
	if err := s.CloseNoop(t.Context(), noopInput()); err != nil {
		t.Fatalf("CloseNoop: %v", err)
	}
	got := readCloseRows(t, s)
	st := got.State
	if st.Generation != closeGen || st.BaselineRef != testRef(closeGen, "old").URI || st.BaselineSHA256 != testRef(closeGen, "old").SHA256 {
		t.Errorf("generation/baseline moved: %d %q %q", st.Generation, st.BaselineRef, st.BaselineSHA256)
	}
	if st.Availability != model.AvailabilityAvailable || st.LeaseOwner != "" || st.ActiveOperationID != "" || st.LeaseExpiresAt != 0 || st.LeaseRunID != "" {
		t.Errorf("lease not released: %+v", st)
	}
	if op := got.Op; op.Status != model.OpNoop || op.Phase != model.PhaseDone || op.Revision != 4 || op.ClosedGeneration != 0 || op.BaseGeneration != closeGen {
		t.Errorf("OP = %+v", op)
	}
	if fake.Len() != rows {
		t.Fatalf("rows = %d, want %d", fake.Len(), rows)
	}
	if !model.OpNoop.IsFinal() {
		t.Fatal("NOOP must be final")
	}
}

// A lost lease, the wrong generation or a bad status never write.
func TestCloseNoopRefusals(t *testing.T) {
	t.Parallel()
	for name, tweak := range map[string]func(*NoopInput){
		"other owner":      func(in *NoopInput) { in.Fence.Owner = "someone-else" },
		"stale epoch":      func(in *NoopInput) { in.Fence.Epoch = closeEpoch - 1 },
		"generation moved": func(in *NoopInput) { in.BaseGeneration = closeGen + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, _ := newTestStore(t)
			closeFixture(t, s, model.DirectionForward)
			in := noopInput()
			tweak(&in)
			var tce *TransactionCanceledError
			if err := s.CloseNoop(t.Context(), in); !errors.As(err, &tce) {
				t.Fatalf("err = %v, want TransactionCanceledError", err)
			}
			if op := mustGetOp(t, s, "op-X"); op.Status != model.OpRunning {
				t.Fatalf("op = %+v, want untouched", op)
			}
		})
	}
	in := noopInput()
	in.FromStatus = model.OpBlocked
	if _, err := NoopWrites(in); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("a BLOCKED op cannot end NOOP: %v", err)
	}
}
