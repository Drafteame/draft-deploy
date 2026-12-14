package run

import (
	"context"
	"errors"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// The same request id after its operation ended FAILED: the deploy does not run again,
// exits with an error (1) and a FAILED report with failReason, failedStep and the
// operation id, and NO operation is created, no lease taken, nothing changed.
func TestARerunOfAFailedRequestExitsWithAnErrorAndCreatesNothing(t *testing.T) {
	e, res, err := pendingMove(t, false, false) // req-1 ends FAILED
	if !errors.As(err, new(*OperationFailedError)) {
		t.Fatalf("setup: %v", err)
	}
	rowsBefore, mutBefore := e.ddb.Len(), e.mutations()
	stBefore, _ := e.store.GetState(t.Context(), rPK)
	in := e.execInput("", "x2")
	in.PackageHash = res.OpID // any hash: the request resolves before the package is read
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in.PackageHash, in.RequestID = h, "req-1"
	rep, err := Deploy(t.Context(), e.execDeps(), in)
	var of *OperationFailedError
	if !errors.As(err, &of) || rep.ExitCode != ExitFailed || rep.Result != "FAILED" || rep.FailReason != "VERIFIED_NOT_APPLIED" ||
		rep.FailedStep == 0 || rep.OperationID != res.OpID {
		t.Fatalf("report %+v err %v", rep, err)
	}
	if e.ddb.Len() != rowsBefore {
		t.Fatalf("rows %d -> %d: the re-run created or changed something", rowsBefore, e.ddb.Len())
	}
	if st, _ := e.store.GetState(t.Context(), rPK); st != stBefore {
		t.Fatalf("state changed: %+v -> %+v", stBefore, st)
	}
	if e.mutations() != mutBefore {
		t.Fatal("the re-run changed AWS")
	}
}

// The re-run's run span is catalogued: resolution "failed", outcome failed, and it ends.
func TestARerunOfAFailedRequestIsTracedAsFailed(t *testing.T) {
	e, _, _ := pendingMove(t, false, false)
	rec, ctx := telemetrytest.NewRecorder(t)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x2")
	in.RequestID = "req-1"
	if _, err := Deploy(ctx, e.execDeps(), in); err == nil {
		t.Fatal("must be an error")
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, string(telemetry.AttrDeployRequestResolution), "failed")
	run.RequireAttr(t, string(telemetry.AttrDeployOutcome), "failed")
}

// Executor level: a's alias moved (CONFIRMED), then b's UPDATE_ALIAS FAILED verified not
// applied: a is restored and the operation closes ROLLED_BACK, never FAILED.
func TestVerifiedNotAppliedMoveAfterAnotherAliasMovedClosesRolledBackNotFailed(t *testing.T) {
	e, s, x := movedA(t)
	notApplied := func(c context.Context) (bool, string, error) { return false, "", nil }
	serr := inject(t, s, model.StepUpdateAlias, errors.New("connection reset by peer"), notApplied)
	res, err := x.failStep(serr)
	var rb *RolledBackError
	if !errors.As(err, &rb) || errors.As(err, new(*OperationFailedError)) || res.Status != model.OpRolledBack {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
		t.Fatalf("a alias = %s %v", v, w)
	}
}

// failCloseSetup is an executor that holds the lease with a verified-not-applied move as
// its failure, ready to close FAILED; rec counts the recovery.close spans.
func failCloseSetup(t *testing.T, wrap func(*env)) (*env, *executor, *telemetrytest.Recorder, error) {
	t.Helper()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	if wrap != nil {
		wrap(e) // before any goroutine uses the table
	}
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(ctx, e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	x := newExecutor(s)
	if err := x.start(); err != nil {
		t.Fatal(err)
	}
	notApplied := func(c context.Context) (bool, string, error) { return false, "", nil }
	serr := inject(t, s, model.StepUpdateAlias, errors.New("connection reset by peer"), notApplied)
	x.noteFailed()
	return e, x, rec, serr
}

// A lost answer of the failed close is re-sent (the same input, recognised as our own
// write) and the operation still ends FAILED.
func TestFailedCloseIsRetriedAfterALostAnswer(t *testing.T) {
	e, x, rec, serr := failCloseSetup(t, nil)
	e.flaky.loseTransactAnswers(1)
	res, err := x.closeFailed(serr)
	if !errors.As(err, new(*OperationFailedError)) || res.Status != model.OpFailed {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if n := len(rec.Named(telemetry.SpanClose)); n != 2 {
		t.Fatalf("close spans = %d, want the lost attempt and the re-send", n)
	}
	if st, _ := e.store.GetState(t.Context(), rPK); st.Availability != model.AvailabilityAvailable || st.Generation != 1 {
		t.Fatalf("state = %+v", st)
	}
}

// A canceled transaction (the lease is not ours any more) is never re-sent: one
// attempt, then the operation blocks with the detail (it cannot even write the block
// without the lease, and says so).
func TestFailedCloseIsNotRetriedWhenTheTransactionWasCanceled(t *testing.T) {
	e, x, rec, serr := failCloseSetup(t, nil)
	stealLease(t, e, x.s)
	_, err := x.closeFailed(serr)
	if err == nil || errors.As(err, new(*OperationFailedError)) || !errors.Is(err, store.ErrTransactionCanceled) && !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("err = %v", err)
	}
	if n := len(rec.Named(telemetry.SpanClose)); n != 1 {
		t.Fatalf("close spans = %d: a canceled transaction must not be re-sent", n)
	}
}

// failTransacts makes every transaction fail with a transient error once armed.
type failTransacts struct {
	awsapi.DynamoDB
	armed atomic.Bool
}

func (f *failTransacts) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if f.armed.Load() {
		return nil, &cdbTimeoutError{op: "TransactWriteItems"}
	}
	return f.DynamoDB.TransactWriteItems(ctx, in, o...)
}

// If the close cannot be written after the bounded attempts (a transient error every
// time), the same input was sent that many times and the operation does NOT report
// FAILED: it blocks, with the detail.
func TestFailedCloseGivesUpAfterTheBoundedAttemptsAndDoesNotReportFailed(t *testing.T) {
	var ft *failTransacts
	e, x, rec, serr := failCloseSetup(t, func(e *env) {
		ft = &failTransacts{DynamoDB: e.ddb}
		e.flaky.DynamoDB = ft
	})
	_ = e
	ft.armed.Store(true)
	_, err := x.closeFailed(serr)
	if err == nil || errors.As(err, new(*OperationFailedError)) || !errors.Is(err, engine.ErrWriteRetriesExhausted) {
		t.Fatalf("err = %v", err)
	}
	if n := len(rec.Named(telemetry.SpanClose)); n != engine.DefaultMaxAttempts {
		t.Fatalf("close spans = %d, want %d", n, engine.DefaultMaxAttempts)
	}
}
