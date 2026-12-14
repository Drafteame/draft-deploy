package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

var exitPK = model.PartitionKey("111111111111", "us-east-2", "orders", "dev")

func exitFixture(t *testing.T) (*Store, model.State) {
	t.Helper()
	s, _, _ := newTestStore(t)
	st := model.State{
		Key: model.Key{PK: exitPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 3, LeaseEpoch: 4,
		BaselineRef: testRef(3, "old").URI, BaselineSHA256: testRef(3, "old").SHA256,
	}
	mustDo(t, s, Create(st))
	return s, st
}

func exitInput(st model.State) ExitInput {
	return ExitInput{State: st, OpID: "op-exit-1", Actor: "role:operator", StackID: "arn:aws:cloudformation:us-east-2:111111111111:stack/orders-dev/abc"}
}

// The exit is one transaction: the EXIT op and the markers. Nothing is deleted; generation and baseline stay.
func TestExitWritesTheOperationAndTheMarkers(t *testing.T) {
	t.Parallel()
	s, st := exitFixture(t)
	if _, err := s.Exit(t.Context(), exitInput(st)); err != nil {
		t.Fatalf("Exit: %v", err)
	}
	got, err := s.GetStateRaw(t.Context(), exitPK)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Exited || got.ExitedGeneration != 3 || got.ExitOpID != "op-exit-1" || got.ExitedStackID == "" || got.ExitedAt != testNow.UnixMilli() {
		t.Fatalf("markers = %+v", got)
	}
	if got.Generation != 3 || got.BaselineRef != st.BaselineRef || got.BaselineSHA256 != st.BaselineSHA256 || got.Availability != model.AvailabilityAvailable || got.LeaseEpoch != 5 {
		t.Fatalf("generation, baseline or availability moved: %+v", got)
	}
	op, err := s.GetOp(t.Context(), exitPK, "op-exit-1")
	if err != nil {
		t.Fatal(err)
	}
	if op.Kind != model.OpKindExit || op.Status != model.OpSucceeded || op.BaseGeneration != 3 || op.Actor != "role:operator" || op.StackID == "" || op.At != testNow.UnixMilli() {
		t.Fatalf("op = %+v", op)
	}
}

// An exited service is refused by GetState with the message of the ticket; GetStateRaw still reads it.
func TestGetStateRefusesAnExitedService(t *testing.T) {
	t.Parallel()
	s, st := exitFixture(t)
	if _, err := s.GetState(t.Context(), exitPK); err != nil {
		t.Fatalf("before the exit: %v", err)
	}
	if _, err := s.Exit(t.Context(), exitInput(st)); err != nil {
		t.Fatal(err)
	}
	_, err := s.GetState(t.Context(), exitPK)
	var se *ServiceExitedError
	if !errors.Is(err, ErrServiceExited) || !errors.As(err, &se) {
		t.Fatalf("err = %v, want ServiceExitedError", err)
	}
	want := "service orders/dev left draft-deploy on " + testNow.UTC().Format("2006-01-02") + " (stack arn:aws:cloudformation:us-east-2:111111111111:stack/orders-dev/abc): onboard it again to bring it back"
	if err.Error() != want {
		t.Fatalf("message = %q, want %q", err.Error(), want)
	}
	if _, err := s.GetStateRaw(t.Context(), exitPK); err != nil {
		t.Fatalf("raw read: %v", err)
	}
}

// Re-sending the same exit after a lost answer is recognised as our own write.
func TestExitReplayIsOurOwnWrite(t *testing.T) {
	t.Parallel()
	s, st := exitFixture(t)
	in := exitInput(st)
	if _, err := s.Exit(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	info, err := s.Exit(t.Context(), in)
	if err != nil || !info.OwnReplay {
		t.Fatalf("replay: info %+v, err %v, want our own write", info, err)
	}
}

// A deploy that read STATE before the exit cannot reserve it afterwards (leaseEpoch moved).
func TestExitFencesOutAReservationReadBeforeIt(t *testing.T) {
	t.Parallel()
	s, st := exitFixture(t)
	if _, err := s.Exit(t.Context(), exitInput(st)); err != nil {
		t.Fatal(err)
	}
	w, _, err := s.AcquireWrite(st, Owner{Name: "deploy-1", RunID: "1/1"}, st.Generation, "op-late")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Do(t.Context(), w); err == nil {
		t.Fatal("a reservation read before the exit was accepted")
	}
}

// The exit needs an AVAILABLE service without operation; it never overwrites a second exit.
func TestExitRefusals(t *testing.T) {
	t.Parallel()
	_, st := exitFixture(t)
	for name, tweak := range map[string]func(*model.State){
		"busy":      func(s *model.State) { s.Availability = model.AvailabilityBusy },
		"active op": func(s *model.State) { s.ActiveOperationID = "op-1" },
		"exited":    func(s *model.State) { s.Exited = true },
	} {
		in := exitInput(st)
		tweak(&in.State)
		if _, err := ExitWrites(time.Now(), in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", name, err)
		}
	}
	// The generation moved after the read: the conditional write refuses and nothing is written.
	s, st := exitFixture(t)
	in := exitInput(st)
	in.State.Generation = 9
	if _, err := s.Exit(t.Context(), in); err == nil {
		t.Fatal("an exit over a stale generation was accepted")
	}
	if _, err := s.GetOp(t.Context(), exitPK, "op-exit-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the op was written: %v", err)
	}
	if !strings.Contains(ReonboardOpID(4), "4") {
		t.Fatal("reonboard op id")
	}
}
