package store

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func TestCloseSpanOnSuccess(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	if err := s.Close(ctx, closeInput(model.DirectionForward)); err != nil {
		t.Fatal(err)
	}
	sp := rec.One(t, telemetry.SpanClose)
	sp.RequireAttr(t, "db.transaction.items", int64(4)) // STATE, OP, two FUNCTION
	sp.RequireAttr(t, "db.own_write", false)
	sp.RequireAttr(t, "db.condition_failed", false)
	if len(sp.EventsNamed(telemetry.EventOwnWriteRecognized)) != 0 {
		t.Fatal("a plain close must not emit own_write_recognized")
	}
}

func TestCloseSpanOnOwnReplay(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := closeInput(model.DirectionForward)
	if err := s.Close(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(ctx, in); err != nil {
		t.Fatalf("replay = %v", err)
	}
	spans := rec.Named(telemetry.SpanClose)
	if len(spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(spans))
	}
	replay := spans[1]
	replay.RequireAttr(t, "db.own_write", true)
	replay.RequireAttr(t, "db.condition_failed", true) // DBInfo: lost race OR own write
	if len(replay.EventsNamed(telemetry.EventOwnWriteRecognized)) != 1 {
		t.Fatal("the replay must emit own_write_recognized once")
	}
}

func TestCloseSpanWhenFenceIsLost(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := closeInput(model.DirectionForward)
	in.Fence.Epoch = closeEpoch - 1
	if err := s.Close(ctx, in); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v", err)
	}
	sp := rec.One(t, telemetry.SpanClose)
	sp.RequireError(t, telemetry.ClassConditionalFailed)
	sp.RequireAttr(t, "db.condition_failed", true)
	sp.RequireAttr(t, "db.own_write", false)
}

func TestCloseSpanWhenResultIsUnknown(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, lost := newLostStore(t, false)
	closeFixture(t, s, model.DirectionForward)
	lost.arm()
	err := s.Close(ctx, closeInput(model.DirectionForward))
	if !errors.Is(err, ErrResultUnknown) {
		t.Fatalf("err = %v, want ErrResultUnknown", err)
	}
	rec.One(t, telemetry.SpanClose).RequireError(t, telemetry.ClassLostResponse)
}

func TestCloseSpanOnInvalidInput(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, g := newTestStore(t)
	in := closeInput(model.DirectionForward)
	in.Baseline = baseline.Ref{}
	if err := s.Close(ctx, in); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	rec.One(t, telemetry.SpanClose).RequireError(t, telemetry.ClassValidation)
	if g.Calls() != 0 {
		t.Fatal("invalid input must not reach DynamoDB")
	}
}

// TestCloseSpanHasNoValues: nothing the caller passes (baseline URI, hash,
// adopt reason) ends up in the span as a value.
func TestCloseSpanHasNoValues(t *testing.T) {
	t.Parallel()
	// A hex sentinel: it must be a valid baseline hash to get past the Ref check.
	const secret = "5ec2e75ec2e75ec2e75ec2e75ec2e75ec2e75ec2e75ec2e75ec2e75ec2e75ec2"
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := closeInput(model.DirectionForward)
	in.Baseline = baseline.Ref{URI: "s3://b/" + baseline.Key("platform-test", "dev", closeGen+1, secret), SHA256: secret}
	in.Fence.Epoch = closeEpoch - 1 // an error path too: its message must not carry values
	in.OpChanges = []Change{Set("adoptReason", secret)}
	_ = s.Close(ctx, in)
	in.Fence.Epoch = closeEpoch
	if err := s.Close(ctx, in); err != nil {
		t.Fatal(err)
	}
	telemetrytest.AssertNoValue(t, rec, secret)
}

// TestCloseRetryWithSameURIAndOtherSHAIsNotOurs: a retry that points at the same
// baseline URI but another hash is a different close, not a replay.
func TestCloseRetryWithSameURIAndOtherSHAIsNotOurs(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := closeInput(model.DirectionForward)
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	other := in
	other.Baseline = testRef(closeGen+1, "another")
	if err := s.Close(t.Context(), other); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("retry = %v, want ErrTransactionCanceled", err)
	}
	if st := mustGetState(t, s); st.BaselineSHA256 != testRef(closeGen+1, "new").SHA256 {
		t.Fatalf("sha = %q: the first close must stay", st.BaselineSHA256)
	}
}
