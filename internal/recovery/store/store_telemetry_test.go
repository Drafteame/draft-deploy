package store

import (
	"errors"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func TestClassOfEachSentinel(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))

	lostStore, lost := newLostStore(t, false)
	lost.arm()
	lostErr := lostStore.Do(ctx, Create(testOp("op-L", 1, model.OpPending)))

	lostTxn, lost2 := newLostStore(t, false)
	lost2.arm()
	lostTxnErr := lostTxn.Transact(ctx, Create(testOp("op-L", 1, model.OpPending)))

	status500 := &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 500}}, Err: errors.New("boom")}}
	s500, _ := New(failingDB{err: status500}, testTable)
	err500 := s500.Do(ctx, Create(testOp("op-5", 1, model.OpPending)))

	throttled, _ := New(failingDB{err: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}}, testTable)
	errThrottle := throttled.Do(ctx, Create(testOp("op-T", 1, model.OpPending)))

	_, errNotFound := s.GetOp(ctx, testPK, "ghost")
	errCondition := s.Do(ctx, Create(testOp("op-X", 1, model.OpRunning)))
	errTxn := s.Transact(ctx, Create(testOp("op-X", 1, model.OpRunning)), Create(testOp("op-Y", 1, model.OpPending)))
	errInvalid := s.Do(ctx, UpdateRow(opKey("op-X"), 1, []Change{Set("bogus", 1)}))

	retryable := func(code string) error {
		st, _ := New(txnStubDB{reasons: []types.CancellationReason{
			{Code: aws.String("ConditionalCheckFailed")}, {Code: aws.String(code)}}}, testTable)
		return st.Transact(ctx, Create(testOp("a", 1, model.OpPending)), Create(testOp("b", 1, model.OpPending)))
	}

	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"ErrConditionFailed":                  {errCondition, telemetry.ClassConditionalFailed},
		"ErrTransactionCanceled":              {errTxn, telemetry.ClassConditionalFailed},
		"ErrNotFound":                         {errNotFound, telemetry.ClassNotFound},
		"ErrInvalidInput":                     {errInvalid, telemetry.ClassValidation},
		"ErrResultUnknown (timeout, write)":   {lostErr, telemetry.ClassLostResponse},
		"ErrResultUnknown (timeout, txn)":     {lostTxnErr, telemetry.ClassLostResponse},
		"ErrResultUnknown (5xx)":              {err500, telemetry.ClassLostResponse},
		"throttling stays throttle":           {errThrottle, telemetry.ClassThrottle},
		"mixed TransactionConflict":           {retryable("TransactionConflict"), telemetry.ClassConflict},
		"mixed ThrottlingError":               {retryable("ThrottlingError"), telemetry.ClassThrottle},
		"mixed ProvisionedThroughputExceeded": {retryable("ProvisionedThroughputExceeded"), telemetry.ClassThrottle},
		"mixed ValidationError":               {retryable("ValidationError"), telemetry.ClassValidation},
	} {
		if tc.err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if got := telemetry.ClassifyError(tc.err); got != tc.want {
			t.Errorf("%s: class = %q, want %q (err: %v)", name, got, tc.want, tc.err)
		}
	}
	if !errors.Is(lostErr, ErrResultUnknown) || errors.Is(errThrottle, ErrResultUnknown) {
		t.Errorf("ErrResultUnknown must mark a timeout and not a throttle")
	}
}

func TestWriteInfoOwnReplayAndItems(t *testing.T) {
	t.Parallel()
	acquire := func() []Write {
		return []Write{
			UpdateState(testPK, Fence{Owner: "", Epoch: 3}, []Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", int64(4))}),
			Create(testOp("op-X", 1, model.OpPending)),
		}
	}
	free := model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, LeaseEpoch: 3}

	t.Run("plain success is not an own replay", func(t *testing.T) {
		t.Parallel()
		rec, ctx := telemetrytest.NewRecorder(t)
		s, _, _ := newTestStore(t)
		mustDo(t, s, Create(free))
		sctx, end := telemetry.Start(ctx, telemetry.SpanClose)
		info, err := s.TransactInfo(sctx, acquire()...)
		end(err)
		if err != nil || info.OwnReplay || info.Items != 2 {
			t.Fatalf("info = %+v, err = %v; want Items 2, OwnReplay false", info, err)
		}
		if ev := rec.One(t, telemetry.SpanClose).EventsNamed(telemetry.EventOwnWriteRecognized); len(ev) != 0 {
			t.Fatalf("own_write_recognized on a plain success: %v", ev)
		}
		info, err = s.DoInfo(t.Context(), Create(testOp("op-Y", 1, model.OpPending)))
		if err != nil || info.OwnReplay || info.Items != 1 {
			t.Fatalf("DoInfo = %+v, %v", info, err)
		}
	})
	t.Run("own replay of a transaction", func(t *testing.T) {
		t.Parallel()
		rec, ctx := telemetrytest.NewRecorder(t)
		s, lost := newLostStore(t, false)
		mustDo(t, s, Create(free))
		lost.arm()
		_, err := s.TransactInfo(t.Context(), acquire()...)
		assertAmbiguous(t, err)
		sctx, end := telemetry.Start(ctx, telemetry.SpanClose)
		info, err := s.TransactInfo(sctx, acquire()...)
		end(err)
		if err != nil || !info.OwnReplay || info.Items != 2 {
			t.Fatalf("info = %+v, err = %v; want OwnReplay true, Items 2", info, err)
		}
		ev := rec.One(t, telemetry.SpanClose).EventsNamed(telemetry.EventOwnWriteRecognized)
		if len(ev) != 1 || !ev[0].Attrs["db.own_write"].AsBool() {
			t.Fatalf("events = %+v, want one own_write_recognized with db.own_write=true", ev)
		}
	})
	t.Run("own replay of a single write", func(t *testing.T) {
		t.Parallel()
		rec, ctx := telemetrytest.NewRecorder(t)
		s, lost := newLostStore(t, false)
		mustDo(t, s, Create(testOp("op-X", 1, model.OpPending)))
		w := UpdateRow(opKey("op-X"), 1, []Change{Set("status", model.OpRunning)})
		lost.arm()
		assertAmbiguous(t, s.Do(t.Context(), w))
		sctx, end := telemetry.Start(ctx, telemetry.SpanClose)
		info, err := s.DoInfo(sctx, w)
		end(err)
		if err != nil || !info.OwnReplay || info.Items != 1 {
			t.Fatalf("info = %+v, err = %v", info, err)
		}
		if ev := rec.One(t, telemetry.SpanClose).EventsNamed(telemetry.EventOwnWriteRecognized); len(ev) != 1 {
			t.Fatalf("events = %+v, want one", ev)
		}
	})
	t.Run("failures are not own replays and keep Items", func(t *testing.T) {
		t.Parallel()
		rec, ctx := telemetrytest.NewRecorder(t)
		s, _, g := newTestStore(t)
		mustDo(t, s, Create(testOp("op-X", 1, model.OpRunning)))
		sctx, end := telemetry.Start(ctx, telemetry.SpanClose)
		info, err := s.DoInfo(sctx, UpdateRow(opKey("op-X"), 9, []Change{Set("status", model.OpBlocked)}))
		if !errors.Is(err, ErrConditionFailed) || info.OwnReplay || info.Items != 1 {
			t.Fatalf("DoInfo = %+v, %v", info, err)
		}
		info, err = s.TransactInfo(sctx, Create(testOp("op-X", 1, model.OpRunning)), Create(testOp("op-Z", 1, model.OpPending)), Create(testOp("op-W", 1, model.OpPending)))
		if info.Items != 3 || info.OwnReplay {
			t.Fatalf("TransactInfo = %+v, %v; want Items 3", info, err)
		}
		end(err)
		rec.One(t, telemetry.SpanClose).RequireError(t, telemetry.ClassConditionalFailed)
		before := g.Calls()
		info, err = s.TransactInfo(t.Context())
		if !errors.Is(err, ErrInvalidInput) || info.Items != 0 || g.Calls() != before {
			t.Fatalf("refused transaction: info = %+v, err = %v", info, err)
		}
		if info, _ = s.DoInfo(t.Context(), Write{}); info.Items != 0 {
			t.Fatalf("refused write: Items = %d, want 0", info.Items)
		}
	})
}

// The store puts no row content in errors or events: a secret-looking value in a
// row never reaches telemetry.
func TestNoRowValuesReachTelemetry(t *testing.T) {
	t.Parallel()
	const secret = "SECRET-SENTINEL-VALUE-7f3a9c1e"
	rec, ctx := telemetrytest.NewRecorder(t)
	s, _, _ := newTestStore(t)
	step := testStep("op-X", 1, model.StepIntent)
	step.Desired, step.Result = secret, secret
	mustDo(t, s, Create(step))
	other := step
	other.Desired = "other"
	sctx, end := telemetry.Start(ctx, telemetry.SpanClose)
	_, err := s.DoInfo(sctx, Create(other))
	end(err)
	rec.One(t, telemetry.SpanClose).RequireError(t, telemetry.ClassConditionalFailed)
	telemetrytest.AssertNoValue(t, rec, secret)
}
