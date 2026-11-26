package store

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func failInput() FailInput {
	return FailInput{
		PK: testPK, OpID: "op-X", OpRevision: 3,
		Fence:          Fence{Owner: closeOwner, Epoch: closeEpoch},
		BaseGeneration: closeGen,
		Reason:         model.FailVerifiedNotApplied,
		FailedStep:     9,
	}
}

// assertFailed: the OP ended FAILED and the lease is released, but generation,
// baseline and the FUNCTION rows are exactly as the fixture left them.
func assertFailed(t *testing.T, got closeRows) {
	t.Helper()
	st := got.State
	if st.Generation != closeGen || st.BaselineRef != "s3://b/baselines/platform-test/dev/12.json" || st.BaselineSHA256 != "old-sha" {
		t.Errorf("generation/baseline moved: %d %q %q", st.Generation, st.BaselineRef, st.BaselineSHA256)
	}
	if st.Availability != model.AvailabilityAvailable || st.LeaseOwner != "" || st.ActiveOperationID != "" || st.LeaseExpiresAt != 0 || st.LeaseRunID != "" {
		t.Errorf("lease not released: %+v", st)
	}
	if st.LeaseEpoch != closeEpoch {
		t.Errorf("leaseEpoch = %d, want it kept at %d", st.LeaseEpoch, closeEpoch)
	}
	op := got.Op
	if op.Status != model.OpFailed || op.Phase != model.PhaseDone || op.Revision != 4 || op.Direction != model.DirectionForward ||
		op.FailReason != model.FailVerifiedNotApplied || op.FailedStep != 9 || op.ClosedGeneration != 0 || op.BaseGeneration != closeGen {
		t.Errorf("OP = %+v", op)
	}
	for _, f := range got.Funcs {
		if f.Classification != model.ClassCodeOnly || f.Revision != 1 {
			t.Errorf("FUNCTION %s changed: %+v", f.SK, f)
		}
	}
}

func TestCloseFailedReleasesWithoutRaisingGeneration(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	rows := fake.Len()
	if err := s.CloseFailed(t.Context(), failInput()); err != nil {
		t.Fatalf("CloseFailed: %v", err)
	}
	assertFailed(t, readCloseRows(t, s))
	if fake.Len() != rows {
		t.Fatalf("rows = %d, want %d: a failed close creates nothing", fake.Len(), rows)
	}
}

func TestCloseFailedFromPendingAndWithoutStep(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	mustDo(t, s, UpdateRow(opKey("op-X"), 3, []Change{Set("status", model.OpPending)}))
	in := failInput()
	in.OpRevision, in.FromStatus, in.FailedStep = 4, model.OpPending, 0
	if err := s.CloseFailed(t.Context(), in); err != nil {
		t.Fatalf("CloseFailed: %v", err)
	}
	op := mustGetOp(t, s, "op-X")
	if op.Status != model.OpFailed || op.FailReason != model.FailVerifiedNotApplied || op.FailedStep != 0 {
		t.Fatalf("op = %+v", op)
	}
}

// Fence tests: a lost lease, another owner and a stale epoch never write.
func TestCloseFailedFenceNeverWrites(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, s *Store){
		// takeover: another owner with the next epoch
		"lease lost": func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch},
				[]Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", closeEpoch+1)}))
		},
		// another owner under OUR epoch number
		"other owner": func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch},
				[]Change{Set("leaseOwner", "exec-2")}))
		},
		// we are the owner but the epoch moved on (re-acquired by us, newer turn)
		"newer epoch same owner": func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch},
				[]Change{Set("leaseEpoch", closeEpoch+1)}))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, _ := newTestStore(t)
			closeFixture(t, s, model.DirectionForward)
			setup(t, s)
			before := readCloseRows(t, s)
			err := s.CloseFailed(t.Context(), failInput())
			if !errors.Is(err, ErrTransactionCanceled) {
				t.Fatalf("err = %v, want ErrTransactionCanceled", err)
			}
			if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Fatalf("rows changed:\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}
}

// TestCloseFailedIsAtomicForEachCondition fails each condition in turn: nothing
// changes, not STATE and not OP.
func TestCloseFailedIsAtomicForEachCondition(t *testing.T) {
	t.Parallel()
	type tc struct {
		input func(in *FailInput)
		setup func(t *testing.T, s *Store)
	}
	cases := map[string]tc{
		"state generation": {input: func(in *FailInput) { in.BaseGeneration = closeGen - 1 }},
		"state fence":      {input: func(in *FailInput) { in.Fence.Epoch = closeEpoch - 1 }},
		"op revision":      {input: func(in *FailInput) { in.OpRevision = 9 }},
		"activeOperationId": {setup: func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch}, []Change{Set("activeOperationId", "op-Y")}))
		}},
		"op status": {setup: func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateRow(opKey("op-X"), 3, []Change{Set("status", model.OpBlocked)}))
		}, input: func(in *FailInput) { in.OpRevision = 4 }},
		"op baseGeneration": {setup: func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateRow(opKey("op-X"), 3, []Change{Set("baseGeneration", closeGen-1)}))
		}, input: func(in *FailInput) { in.OpRevision = 4 }},
		"op direction": {setup: func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateRow(opKey("op-X"), 3, []Change{Set("direction", model.DirectionRollback)}))
		}, input: func(in *FailInput) { in.OpRevision = 4 }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, _ := newTestStore(t)
			closeFixture(t, s, model.DirectionForward)
			if c.setup != nil {
				c.setup(t, s)
			}
			before := readCloseRows(t, s)
			in := failInput()
			if c.input != nil {
				c.input(&in)
			}
			if err := s.CloseFailed(t.Context(), in); !errors.Is(err, ErrTransactionCanceled) {
				t.Fatalf("err = %v, want ErrTransactionCanceled", err)
			}
			if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Fatalf("rows changed:\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}
}

// The re-send contract G1-B relies on: the same FailInput sent again after the
// call was applied is a success that changes nothing.
func TestCloseFailedResendIsIdempotent(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := failInput()
	if err := s.CloseFailed(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	first := readCloseRows(t, s)
	for i := range 3 { // a bounded number of re-sends
		if err := s.CloseFailed(t.Context(), in); err != nil {
			t.Fatalf("re-send %d = %v, want idempotent success", i+1, err)
		}
	}
	if again := readCloseRows(t, s); fmt.Sprint(again) != fmt.Sprint(first) {
		t.Fatalf("a re-send changed rows: %+v", again)
	}
	assertFailed(t, first)
}

// ErrResultUnknown (the response was lost after the transaction was applied):
// the re-send is recognised as our own write.
func TestCloseFailedResendAfterErrResultUnknown(t *testing.T) {
	t.Parallel()
	s, lost := newLostStore(t, false)
	closeFixture(t, s, model.DirectionForward)
	lost.arm()
	in := failInput()
	if err := s.CloseFailed(t.Context(), in); !errors.Is(err, ErrResultUnknown) {
		t.Fatalf("first call = %v, want ErrResultUnknown", err)
	}
	if err := s.CloseFailed(t.Context(), in); err != nil {
		t.Fatalf("re-send = %v, want idempotent success", err)
	}
	assertFailed(t, readCloseRows(t, s))
}

// The first attempt was NOT applied (lost before reaching DynamoDB): the re-send
// writes it, once.
func TestCloseFailedResendWhenFirstAttemptWasNotApplied(t *testing.T) {
	t.Parallel()
	s, lost := newLostStore(t, true)
	closeFixture(t, s, model.DirectionForward)
	lost.arm()
	in := failInput()
	err := s.CloseFailed(t.Context(), in)
	if err != nil && !errors.Is(err, ErrResultUnknown) {
		t.Fatalf("first call = %v", err)
	}
	if err := s.CloseFailed(t.Context(), in); err != nil {
		t.Fatalf("re-send = %v", err)
	}
	assertFailed(t, readCloseRows(t, s))
}

// Another process closed the same service in between (Close, new baseline) and
// someone acquired again: our re-send is not ours and writes nothing.
func TestCloseFailedResendWhenAnotherClosedIsNotOurs(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	other := closeInput(model.DirectionForward)
	other.Baseline = baseline.Ref{URI: "s3://b/other.json", SHA256: "other-sha"}
	if err := s.Close(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	before := readCloseRows(t, s)
	if err := s.CloseFailed(t.Context(), failInput()); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) || after.State.Generation != closeGen+1 {
		t.Fatalf("the loser changed rows: %+v", after)
	}
}

// A STATE that looks released (no owner, same epoch, AVAILABLE) but whose OP was
// not failed by us is not an own write.
func TestCloseFailedResendAfterLeaseReleasedElsewhereIsNotOurs(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch},
		[]Change{Remove("leaseOwner"), Remove("activeOperationId"), Set("availability", model.AvailabilityAvailable)}))
	if err := s.CloseFailed(t.Context(), failInput()); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if op := mustGetOp(t, s, "op-X"); op.Status != model.OpRunning {
		t.Fatalf("op = %+v, nothing should have failed it", op)
	}
}

// A re-send with another step is a different close, not a replay.
func TestCloseFailedResendWithOtherStepIsNotOurs(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := failInput()
	if err := s.CloseFailed(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	other := in
	other.FailedStep = in.FailedStep + 1
	if err := s.CloseFailed(t.Context(), other); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("re-send with another step = %v, want ErrTransactionCanceled", err)
	}
	if op := mustGetOp(t, s, "op-X"); op.FailedStep != in.FailedStep {
		t.Fatalf("step = %d: the first close must stay", op.FailedStep)
	}
}

func TestCloseFailedRejectsInvalidInput(t *testing.T) {
	t.Parallel()
	cases := map[string]func(in *FailInput){
		"no owner":         func(in *FailInput) { in.Fence.Owner = "" },
		"no epoch":         func(in *FailInput) { in.Fence.Epoch = 0 },
		"no op":            func(in *FailInput) { in.OpID = "" },
		"no pk":            func(in *FailInput) { in.PK = "" },
		"no reason":        func(in *FailInput) { in.Reason = "" },
		"unknown reason":   func(in *FailInput) { in.Reason = "WHATEVER" },
		"block reason":     func(in *FailInput) { in.Reason = model.FailReason(model.BlockDrift) },
		"negative step":    func(in *FailInput) { in.FailedStep = -1 },
		"from blocked":     func(in *FailInput) { in.FromStatus = model.OpBlocked },
		"from rolling":     func(in *FailInput) { in.FromStatus = model.OpRollingBack },
		"from final":       func(in *FailInput) { in.FromStatus = model.OpSucceeded },
		"negative gen":     func(in *FailInput) { in.BaseGeneration = -1 },
		"negative opr rev": func(in *FailInput) { in.OpRevision = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, fake, g := newTestStore(t)
			in := failInput()
			mutate(&in)
			if err := s.CloseFailed(t.Context(), in); !errors.Is(err, ErrInvalidInput) || g.Calls() != 0 || fake.Len() != 0 {
				t.Fatalf("err = %v, calls %d: must fail before touching DynamoDB", err, g.Calls())
			}
		})
	}
}

// The STATE write is S2's Lease.ReleaseWrite() with NO extras plus the two
// conditions; the OP write sets FAILED and never closedGeneration.
func TestCloseFailedWritesAreTheReleaseWithoutGeneration(t *testing.T) {
	t.Parallel()
	in := failInput()
	ws, err := FailWrites(in)
	if err != nil || len(ws) != 2 {
		t.Fatalf("FailWrites = %d writes, %v", len(ws), err)
	}
	want := UpdateState(testPK, in.Fence, []Change{
		Remove("leaseOwner"), Remove("leaseExpiresAt"), Remove("leaseRunId"), Remove("activeOperationId"),
		Set("availability", model.AvailabilityAvailable),
	}, Eq("generation", in.BaseGeneration), Eq("activeOperationId", in.OpID))
	got := ws[0]
	if got.expr != want.expr || got.cond != want.cond || !reflect.DeepEqual(got.names, want.names) || !reflect.DeepEqual(got.vals, want.vals) {
		t.Fatalf("STATE write differs from ReleaseWrite():\n got %+v\nwant %+v", got, want)
	}
	wantOp := UpdateRow(opKey(in.OpID), in.OpRevision, []Change{
		Set("status", model.OpFailed), Set("phase", model.PhaseDone),
		Set("failReason", in.Reason), Set("failedStep", in.FailedStep),
	}, Eq("direction", model.DirectionForward), Eq("status", model.OpRunning), Eq("baseGeneration", in.BaseGeneration))
	op := ws[1]
	if op.expr != wantOp.expr || op.cond != wantOp.cond || !reflect.DeepEqual(op.names, wantOp.names) || !reflect.DeepEqual(op.vals, wantOp.vals) {
		t.Fatalf("OP write differs:\n got %+v\nwant %+v", op, wantOp)
	}
}

func TestCloseFailedSpanOnSuccess(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	if err := s.CloseFailed(ctx, failInput()); err != nil {
		t.Fatal(err)
	}
	sp := rec.One(t, telemetry.SpanClose)
	sp.RequireAttr(t, "db.transaction.items", int64(2)) // STATE, OP
	sp.RequireAttr(t, "db.own_write", false)
	sp.RequireAttr(t, "db.condition_failed", false)
}

// db.own_write implies db.condition_failed (DBInfo rule).
func TestCloseFailedSpanOnOwnReplay(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := failInput()
	if err := s.CloseFailed(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseFailed(ctx, in); err != nil {
		t.Fatalf("replay = %v", err)
	}
	spans := rec.Named(telemetry.SpanClose)
	if len(spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(spans))
	}
	replay := spans[1]
	replay.RequireAttr(t, "db.own_write", true)
	replay.RequireAttr(t, "db.condition_failed", true)
	if len(replay.EventsNamed(telemetry.EventOwnWriteRecognized)) != 1 {
		t.Fatal("the replay must emit own_write_recognized once")
	}
}

func TestCloseFailedSpanWhenFenceIsLost(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := failInput()
	in.Fence.Epoch = closeEpoch - 1
	if err := s.CloseFailed(ctx, in); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v", err)
	}
	sp := rec.One(t, telemetry.SpanClose)
	sp.RequireError(t, telemetry.ClassConditionalFailed)
	sp.RequireAttr(t, "db.condition_failed", true)
	sp.RequireAttr(t, "db.own_write", false)
}

func TestCloseFailedSpanWhenResultIsUnknownAndInvalid(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, lost := newLostStore(t, false)
	closeFixture(t, s, model.DirectionForward)
	lost.arm()
	if err := s.CloseFailed(ctx, failInput()); !errors.Is(err, ErrResultUnknown) {
		t.Fatalf("err = %v, want ErrResultUnknown", err)
	}
	rec.One(t, telemetry.SpanClose).RequireError(t, telemetry.ClassLostResponse)

	rec2, ctx2 := telemetrytest.NewRecorder(t)
	bad := failInput()
	bad.Reason = ""
	if err := s.CloseFailed(ctx2, bad); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	rec2.One(t, telemetry.SpanClose).RequireError(t, telemetry.ClassValidation)
}

func TestCloseFailedSpanHasNoValues(t *testing.T) {
	t.Parallel()
	const secret = "SECRET-SENTINEL-closefailed-0123456789"
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := failInput()
	in.Fence.Owner = secret
	_ = s.CloseFailed(ctx, in) // error path: the fence owner must not leak
	in.Fence.Owner = closeOwner
	in.OpID = "op-X"
	if err := s.CloseFailed(ctx, in); err != nil {
		t.Fatal(err)
	}
	telemetrytest.AssertNoValue(t, rec, secret)
	telemetrytest.AssertNoValue(t, rec, closeOwner)
}

// Close must never write FAILED (it would raise the generation and write a
// baseline): CloseWrites refuses it too, for any direction.
func TestCloseNeverWritesFailed(t *testing.T) {
	t.Parallel()
	for _, dir := range []model.Direction{model.DirectionForward, model.DirectionRollback} {
		in := closeInput(dir)
		in.FinalStatus = model.OpFailed
		if _, err := CloseWrites(in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: CloseWrites err = %v, want ErrInvalidInput", dir, err)
		}
	}
}

// failedStep is written only when > 0: step 0 ("none") leaves the attribute out.
func TestCloseFailedStepZeroIsNotWritten(t *testing.T) {
	t.Parallel()
	in := failInput()
	in.FailedStep = 0
	ws, err := FailWrites(in)
	if err != nil {
		t.Fatal(err)
	}
	want := UpdateRow(opKey(in.OpID), in.OpRevision, []Change{
		Set("status", model.OpFailed), Set("phase", model.PhaseDone), Set("failReason", in.Reason),
	}, Eq("direction", model.DirectionForward), Eq("status", model.OpRunning), Eq("baseGeneration", in.BaseGeneration))
	if g := ws[1]; g.expr != want.expr || !reflect.DeepEqual(g.names, want.names) || !reflect.DeepEqual(g.vals, want.vals) {
		t.Fatalf("OP write with step 0 = %+v, want %+v", g, want)
	}
}

// An OP still PENDING (default FromStatus is RUNNING) and a STATE with another
// revision of the world (generation moved): nothing is written.
func TestCloseFailedDoesNotWriteWithPendingOpAndMovedState(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	mustDo(t, s, UpdateRow(opKey("op-X"), 3, []Change{Set("status", model.OpPending)}))
	mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch}, []Change{Set("generation", closeGen+1)}))
	before := readCloseRows(t, s)
	in := failInput()
	in.OpRevision = 4 // FromStatus left at the RUNNING default
	if err := s.CloseFailed(t.Context(), in); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("rows changed:\nbefore %+v\nafter  %+v", before, after)
	}
}
