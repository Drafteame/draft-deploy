package run

import (
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// mutations counts the calls that change a function.
func (e *env) mutations() int {
	n := 0
	for _, m := range []string{"CreateFunction", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion", "CreateAlias", "UpdateAlias", "DeleteFunction"} {
		n += e.lam.CallCount(m)
	}
	return n
}

// stealLease lets the lease of the session expire and gives it to another run, as
// R2 does after GitHub says the first run ended. The renewal stops first: with the
// shared virtual clock it would renew the lease again at once.
func stealLease(t *testing.T, e *env, s *Session) {
	t.Helper()
	s.renewer.Stop()
	e.clk.Advance(store.LeaseDuration + time.Minute)
	other, err := store.NewOwner(9999, 1, "thief")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.TakeOver(t.Context(), rPK, other); err != nil {
		t.Fatalf("takeover: %v", err)
	}
}

// A run that lost its lease before the first step changes nothing in AWS and
// cannot write the block either (the fence refuses it): the OP stays as it is for
// R2, and the result says so.
func TestExecuteLostLeaseMakesNoAWSCallAndWritesNoBlock(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	before := e.mutations()
	stealLease(t, e, s)
	res, err := s.Execute()
	if !errors.Is(err, store.ErrLeaseLost) || errors.Is(err, ErrBlocked) {
		t.Fatalf("err = %v", err)
	}
	if e.mutations() != before {
		t.Fatalf("AWS was changed after the lease was lost: %d -> %d", before, e.mutations())
	}
	if res.Status == model.OpBlocked || res.Status == model.OpSucceeded {
		t.Fatalf("result = %+v", res)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	op, _ := e.store.GetOp(t.Context(), rPK, res.OpID)
	if st.Availability != model.AvailabilityBusy || op.Status != model.OpPending {
		t.Fatalf("a process without the lease wrote: state %+v op %+v", st, op)
	}
	rep := reportOfError(err, res, "")
	if rep.Result != "IN_PROGRESS" || rep.ExitCode != ExitInProgress || rep.Reason != string(model.BlockLeaseLost) {
		t.Fatalf("report = %+v", rep)
	}
}

// The work context is canceled (the renewer does it before the lease expires)
// while a step is in flight: nothing else is sent to AWS and the operation blocks
// LEASE_LOST, written under the lease that is still ours with a context of its own.
func TestExecuteCanceledWorkContextBlocksLeaseLostAndStopsAWS(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	// The preflight of the new version cancels the work context, as the renewer does.
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		s.cancel(fmt.Errorf("%w: 30s left", ErrRenewalFailed))
		return fakes.InvokeResult{}, nil
	})
	res, err := s.Execute()
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockLeaseLost {
		t.Fatalf("err = %v", err)
	}
	if e.lam.CallCount("UpdateAlias") != 0 {
		t.Fatal("the alias was moved after the work context was canceled")
	}
	// The preflight already answered when the context was canceled: it is the last
	// step and it is closed, so there is no step to blame; the next one never started.
	rows := e.steps(t, res.OpID)
	if len(rows) != 3 || rows[2].Kind != model.StepPreflight || res.BlockStep != 0 {
		t.Fatalf("ledger %v, block step %d", stepKinds(rows), res.BlockStep)
	}
	st, _ := e.store.GetState(t.Context(), rPK)
	if st.Availability != model.AvailabilityBlocked {
		t.Fatalf("state = %+v", st)
	}
}

// The process dies in the middle of a step (a panic stands for it: nothing after
// it runs, nothing is released): the step is INTENT, the service BUSY and the OP
// RUNNING; a re-run of the same request is told to resume, it does not start over,
// and its session ends cleanly.
func TestExecuteCrashMidStepLeavesIntentAndTheRerunDoesNotStartOver(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	s, err := Run(t.Context(), e.execDeps(), in)
	if err != nil {
		t.Fatal(err)
	}
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		panic("process killed")
	})
	func() {
		defer func() {
			if r := recover(); r != "process killed" {
				t.Fatalf("recovered %v", r)
			}
		}()
		_, _ = s.Execute()
	}()
	s.Finish(nil) // test cleanup only: the dead process would not
	rows := e.steps(t, s.Op.SK[len("OP#"):])
	if last := rows[len(rows)-1]; last.Kind != model.StepPreflight || last.Status != model.StepIntent {
		t.Fatalf("ledger tail = %+v", last)
	}
	op, _ := e.store.GetOp(t.Context(), rPK, s.Op.SK[len("OP#"):])
	st, _ := e.store.GetState(t.Context(), rPK)
	if op.Status != model.OpRunning || st.Availability != model.AvailabilityBusy {
		t.Fatalf("op %+v state %+v", op, st)
	}
	before := e.mutations()
	e.clk.Advance(store.LeaseDuration + time.Minute) // the dead lease expires
	rep, err := Deploy(t.Context(), e.execDeps(), in)
	if !errors.Is(err, ErrResumeRequired) || rep.ExitCode != ExitInProgress || rep.OperationID != opIDOf(s.Op.SK) {
		t.Fatalf("rerun: rep %+v err %v", rep, err)
	}
	if e.mutations() != before {
		t.Fatal("the re-run changed AWS instead of leaving the turn to resume")
	}
}

// A CREATE_FUNCTION left UNKNOWN is resolved with X5's strict verifier: the
// function that exists with the right code closes it CONFIRMED, and the same name
// with another code does not (X2's lenient verifier would have confirmed it).
func TestResolveCreateUsesTheStrictVerifier(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*lifecycle.CreateInput)
		want   model.StepStatus
	}{
		{"the code is the one asked", func(*lifecycle.CreateInput) {}, model.StepConfirmed},
		{"same name, other code", func(in *lifecycle.CreateInput) { in.CodeSHA256 = pkgstoreSHA([]byte("another code")) }, model.StepFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b"})
			s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Finish(nil) })
			e.lam.LoseResponse("CreateFunction", 1)
			for range 40 {
				e.lam.RejectNext("GetFunction", &lambdatypes.ServiceException{Message: ptr("boom")})
			}
			res, err := s.Execute()
			var be *BlockedError
			if !errors.As(err, &be) || be.Reason != model.BlockAWSResultUnknown || res.BlockStep != 1 {
				t.Fatalf("err = %v, result %+v", err, res)
			}
			for range 60 { // let the reads work again
				if _, gerr := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: ptr(rService + "-" + rStage + "-b")}); gerr == nil {
					break
				}
			}
			in := *s.Plan.Steps[0].Spec.Create
			if s.Plan.Steps[0].Kind != model.StepCreateFunction {
				t.Fatalf("first step is %s", s.Plan.Steps[0].Kind)
			}
			tc.mutate(&in)
			rr, err := s.Kit.ResolveCreate(t.Context(), in)
			if rr.Status != tc.want {
				t.Fatalf("resolved %s (%v), want %s", rr.Status, err, tc.want)
			}
		})
	}
}
