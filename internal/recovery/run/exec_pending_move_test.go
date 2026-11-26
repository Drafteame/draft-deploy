package run

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// pendingMoveLambda makes the engine's own verify of the FIRST UpdateAlias unable to
// read (its GetAlias fails once), so the step is left UNKNOWN; failAllReads keeps every
// later read failing too (nobody can decide).
type pendingMoveLambda struct {
	shaLambda
	function     string // only the moves of this function arm the fault (empty: any)
	mu           sync.Mutex
	armed        bool
	failOne      bool
	failAllReads bool
}

func (l *pendingMoveLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	out, err := l.shaLambda.UpdateAlias(ctx, in, o...)
	l.mu.Lock()
	if !l.armed && (l.function == "" || ptrVal(in.FunctionName) == l.function) {
		l.armed, l.failOne = true, true
	}
	l.mu.Unlock()
	return out, err
}

func (l *pendingMoveLambda) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	l.mu.Lock()
	fail := l.failAllReads && l.armed
	if l.failOne {
		l.failOne, fail = false, true
	}
	l.mu.Unlock()
	if fail {
		return nil, errors.New("connection reset by peer")
	}
	return l.shaLambda.GetAlias(ctx, in, o...)
}

func (l *pendingMoveLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	l.mu.Lock()
	fail := l.failAllReads && l.armed
	l.mu.Unlock()
	if fail {
		return nil, errors.New("connection reset by peer")
	}
	return l.shaLambda.GetFunction(ctx, in, o...)
}

// pendingMove runs a deploy whose first alias move (50%) ends with the answer lost
// and the engine's verify unable to read, so the step is UNKNOWN.
func pendingMove(t *testing.T, applied, indeterminate bool) (*env, *Result, error) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := e.execDeps()
	pl := &pendingMoveLambda{shaLambda: d.Clients.Lambda.(shaLambda), failAllReads: indeterminate}
	d.Clients.Lambda, d.Clients.Reader = pl, pl
	if applied {
		e.lam.LoseResponse("UpdateAlias", 1) // applied, the answer is lost
	} else {
		e.lam.RejectNext("UpdateAlias", errors.New("connection reset by peer")) // not applied
	}
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	return e, res, err
}

// The move was applied and its answer lost: verified moved, the step is CONFIRMED, the
// previous version is restored and the operation closes ROLLED_BACK.
func TestPendingAliasMoveThatAppliedIsConfirmedAndRolledBack(t *testing.T) {
	e, res, err := pendingMove(t, true, false)
	var rb *RolledBackError
	if !errors.As(err, &rb) || res.Status != model.OpRolledBack {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
		t.Fatalf("alias = %s %v", v, w)
	}
	var moveStatus model.StepStatus
	for _, r := range e.steps(t, res.OpID) {
		if r.Kind == model.StepUpdateAlias {
			moveStatus = r.Status
			break
		}
	}
	if moveStatus != model.StepConfirmed {
		t.Fatalf("the pending move is %s, want CONFIRMED", moveStatus)
	}
}

// The move was NOT applied and nothing else moved: the step closes FAILED (verified not
// applied) and the operation ends FAILED through S5's CloseFailed: the service is
// AVAILABLE again with no lease, the generation does not change, no baseline is written,
// and the exit code is an error (1) with the failReason and the failed step.
func TestPendingAliasMoveThatDidNotApplyEndsFailedAndReleasesTheService(t *testing.T) {
	e, res, err := pendingMove(t, false, false)
	var of *OperationFailedError
	if !errors.As(err, &of) || of.Reason != model.FailVerifiedNotApplied || res.Status != model.OpFailed || errors.As(err, new(*BlockedError)) {
		t.Fatalf("err = %v result %+v", err, res)
	}
	var move model.Step
	for _, r := range e.steps(t, res.OpID) {
		if r.Kind == model.StepUpdateAlias {
			move = r
		}
	}
	if move.Status != model.StepFailed || res.FailedStep != stepSeq(move) || of.Step != stepSeq(move) {
		t.Fatalf("the move is %s, failed step %d / %d", move.Status, res.FailedStep, of.Step)
	}
	if v, w := aliasOf(t, e, "a"); v != "1" || len(w) != 0 {
		t.Fatalf("alias = %s %v: nothing may have moved", v, w)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	op, _ := e.store.GetOp(t.Context(), rPK, res.OpID)
	if st.Availability != model.AvailabilityAvailable || st.Generation != 1 || st.LeaseOwner != "" || st.ActiveOperationID != "" || st.BaselineRef == "" {
		t.Fatalf("state = %+v", st)
	}
	if op.Status != model.OpFailed || op.FailReason != model.FailVerifiedNotApplied || op.FailedStep != stepSeq(move) || op.ClosedGeneration != 0 {
		t.Fatalf("op = %+v", op)
	}
	if _, err := e.bl.Get(t.Context(), rService, rStage, 2, ""); err == nil {
		t.Fatal("a failed close wrote a baseline")
	}
	rep := reportOfError(err, res, "")
	if rep.Result != "FAILED" || rep.ExitCode != ExitFailed || rep.FailReason != "VERIFIED_NOT_APPLIED" || rep.FailedStep != stepSeq(move) || rep.OperationID != res.OpID {
		t.Fatalf("report = %+v", rep)
	}
}

// Nobody can read AWS: the verify cannot decide, the step stays and the service blocks
// AWS_RESULT_UNKNOWN for resume.
func TestPendingAliasMoveThatCannotBeVerifiedBlocksAWSResultUnknown(t *testing.T) {
	e, res, err := pendingMove(t, true, true)
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockAWSResultUnknown || res.Status != model.OpBlocked {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if strings.Contains(err.Error(), "rollback") {
		t.Fatalf("a restore was attempted for a move nobody could verify: %v", err)
	}
	if n := e.lam.CallCount("UpdateAlias"); n != 1 {
		t.Fatalf("UpdateAlias calls = %d: nothing may be restored when the move could not be verified", n)
	}
	for _, r := range e.steps(t, res.OpID) {
		if r.Kind == model.StepUpdateAlias && r.Status == model.StepConfirmed {
			t.Fatal("an undecided move was confirmed")
		}
	}
}
