package recover

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

func (f *rbFx) stepStatus(seq int64) model.StepStatus {
	f.t.Helper()
	s, err := f.st.GetStep(f.t.Context(), rbPK, rbOp, seq)
	if err != nil {
		f.t.Fatal(err)
	}
	return s.Status
}

// pendingDeploy is a deploy cut during the UPDATE_ALIAS of function a: the step is left in the given
// status and AWS has (moved) or has not the new alias.
func pendingDeploy(t *testing.T, status model.StepStatus, moved bool) (*rbFx, int64) {
	t.Helper()
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.green("a", status, moved)
	seq := f.seq
	f.block()
	return f, seq
}

func TestRollbackResolvesAnAliasMoveLeftPendingBeforeDeciding(t *testing.T) {
	for _, status := range []model.StepStatus{model.StepIntent, model.StepUnknown} {
		t.Run(string(status)+" and applied: confirmed, then restored", func(t *testing.T) {
			f, seq := pendingDeploy(t, status, true)
			res, err := f.rollback("exec-2")
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			f.requireClosed(t, res)
			if got := f.stepStatus(seq); got != model.StepConfirmed {
				t.Fatalf("the pending move is %s, want CONFIRMED by X2's verify", got)
			}
			if f.aliasVersion("a") != "1" {
				t.Fatalf("alias serves %s, want the previous version", f.aliasVersion("a"))
			}
		})
		t.Run(string(status)+" and not applied: failed, nothing to restore, closes ROLLED_BACK", func(t *testing.T) {
			f, seq := pendingDeploy(t, status, false)
			res, err := f.rollback("exec-2")
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			f.requireClosed(t, res)
			if got := f.stepStatus(seq); got != model.StepFailed {
				t.Fatalf("the pending move is %s, want FAILED (verified not applied)", got)
			}
			if f.lam.CallCount("UpdateAlias") != 0 {
				t.Fatal("rollback moved an alias that never moved")
			}
			// R4 closes its own op ROLLED_BACK: CloseFailed is the forward deploy's (a FORWARD op
			// ends FAILED; a rollback is ROLLBACK and ends with Close).
			if op := f.op(); op.Status != model.OpRolledBack || op.FailReason != "" {
				t.Fatalf("OP = %s fail=%q, want ROLLED_BACK with no failReason", op.Status, op.FailReason)
			}
		})
	}
}

func TestRollbackBlocksWhenThePendingStepCannotBeDecided(t *testing.T) {
	f, seq := pendingDeploy(t, model.StepUnknown, true)
	for range 40 {
		f.lam.RejectNext("GetFunction", errors.New("lambda unreachable"))
	}
	_, err := f.rollback("exec-2")
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockAWSResultUnknown || blocked.Step != seq {
		t.Fatalf("err = %v, want blocked AWS_RESULT_UNKNOWN on step %d", err, seq)
	}
	if got := f.stepStatus(seq); got != model.StepUnknown {
		t.Fatalf("the step is %s: an undecidable verify leaves it as it was", got)
	}
	if f.lam.CallCount("UpdateAlias") != 1 { // only the fixture's move
		t.Fatalf("UpdateAlias called %d times: nothing may change on a step nobody could read", f.lam.CallCount("UpdateAlias"))
	}
	if s := f.state(); s.Availability != model.AvailabilityBlocked || s.Generation != 1 {
		t.Fatalf("STATE = %+v, want BLOCKED at generation 1", s)
	}
}

// PREFLIGHT and VALIDATE_* read or invoke: a rollback closes them FAILED, never CONFIRMED by a verify and
// never with a result it did not measure.
func TestRollbackClosesAValidationLeftPendingFailedNeverPassed(t *testing.T) {
	for _, kind := range []model.StepKind{model.StepPreflight, model.StepValidateStage, model.StepValidateService} {
		t.Run(string(kind), func(t *testing.T) {
			f := newRBFx(t, "a")
			f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
			f.recordBaseline("a", "1", model.TrafficLow)
			f.moveToGreen("a", model.StepConfirmed)
			seq := f.step(kind, model.StepUnknown, map[string]any{"alias": "live", "function": rbName("a"), "kind": "service", "version": "2"})
			f.block()
			res, err := f.rollback("exec-2")
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			f.requireClosed(t, res)
			row, err := f.st.GetStep(t.Context(), rbPK, rbOp, seq)
			if err != nil {
				t.Fatal(err)
			}
			if row.Status != model.StepFailed || strings.Contains(row.Result, "passed") {
				t.Fatalf("%s = %s %q, want FAILED with no result", kind, row.Status, row.Result)
			}
		})
	}
}

// The steps whose desired value does not name the function cannot be read by rollback: it refuses before
// taking the turn, and nothing changes.
func TestRollbackRefusesAPendingStepItCannotRead(t *testing.T) {
	for _, kind := range []model.StepKind{model.StepCreateFunction, model.StepUpdateCode, model.StepPublishVersion, model.StepUpdatePublishedConfig, model.StepEnsureIAM, model.StepSyncTriggers} {
		for _, status := range []model.StepStatus{model.StepIntent, model.StepUnknown} {
			t.Run(string(kind)+"/"+string(status), func(t *testing.T) {
				f := newRBFx(t, "a")
				f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
				f.recordBaseline("a", "1", model.TrafficLow)
				f.moveToGreen("a", model.StepConfirmed)
				f.step(kind, status, map[string]any{"codeSha256": "x"})
				f.block()
				writes, moves := f.db.writes.Load(), f.lam.CallCount("UpdateAlias")
				_, err := f.rollback("exec-2")
				if !errors.Is(err, ErrRollbackPending) || !strings.Contains(err.Error(), "resume") {
					t.Fatalf("err = %v, want ErrRollbackPending pointing at resume", err)
				}
				f.requireUntouched(t, writes)
				if f.lam.CallCount("UpdateAlias") != moves {
					t.Fatal("AWS was changed by a refusal")
				}
			})
		}
	}
}

func TestRollbackResolvesAPendingFieldAndDeleteAndAPI(t *testing.T) {
	t.Run("a field left UNKNOWN: verify reads it", func(t *testing.T) {
		f := newRBFx(t, "a")
		f.startDeploy(map[string]model.Classification{"a": model.ClassConfigOnly})
		f.setReserved("a", i32(9)) // applied
		seq := f.step(model.StepUpdateUnpublishedField, model.StepUnknown, map[string]any{"field": "reserved_concurrency", "function": rbName("a"), "value": 9})
		f.block()
		res, err := f.rollback("exec-2")
		if err != nil {
			t.Fatalf("rollback: %v", err)
		}
		f.requireClosed(t, res)
		if got := f.stepStatus(seq); got != model.StepConfirmed {
			t.Fatalf("the pending field is %s, want CONFIRMED (AWS has it)", got)
		}
		if got := f.reserved("a"); got != nil {
			t.Fatalf("reserved = %v, want the baseline (no limit; the deploy's 9 was a cap)", *got)
		}
	})
	t.Run("a stage promotion left INTENT and applied", func(t *testing.T) {
		f := newRBFx(t, "a")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
		f.api.stage = "dep-2"
		seq := f.step(model.StepReconcileHTTPAPI, model.StepIntent, map[string]any{"action": "reconcile", "apiId": "api1", "stage": "$default", "previousDeployment": "dep-1"})
		f.block()
		res, err := f.rollback("exec-2")
		if err != nil {
			t.Fatalf("rollback: %v", err)
		}
		f.requireClosed(t, res)
		if f.stepStatus(seq) != model.StepConfirmed || f.api.served() != "dep-1" {
			t.Fatalf("step %s, stage %q", f.stepStatus(seq), f.api.served())
		}
	})
	t.Run("a delete left INTENT counts as irreversible until verified", func(t *testing.T) {
		f := newRBFxWith(t, nil, "a", "d")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "d": model.ClassDelete})
		f.step(model.StepDeleteFunction, model.StepIntent, map[string]any{"alias": "live", "function": rbName("d"), "mode": "after_validation"})
		f.block()
		writes := f.db.writes.Load()
		if _, err := f.rollback("exec-2"); !errors.Is(err, ErrRollbackIrreversible) {
			t.Fatalf("err = %v, want the irreversible refusal (the delete may have gone through)", err)
		}
		f.requireUntouched(t, writes)
		// Accepted, and the delete did NOT go through: the function stays in the baseline.
		in := f.input("exec-2")
		in.AcceptIrreversible = true
		res, err := Rollback(t.Context(), f.deps(), in)
		if err != nil {
			t.Fatalf("rollback: %v", err)
		}
		f.requireClosed(t, res)
		doc, err := f.bl.Get(t.Context(), "svc", "dev", 2, f.state().BaselineSHA256)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := doc.Snapshot.Functions["d"]; !ok || !f.exists("d") {
			t.Fatal("a delete that verify found not applied must leave the function in the baseline")
		}
	})
}

// --- the rollback itself is cut or fails: run it again --------------------------------

func TestRollbackAfterAFailureIsResumedAndFinishes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		inject    func(f *rbFx)
		wantBlock model.BlockReason
	}{
		{"the restore of an alias is rejected", func(f *rbFx) {
			f.lam.RejectNext("UpdateAlias", &lambdatypes.InvalidParameterValueException{Message: aws.String("no")})
		}, model.BlockAWSError},
		{"a created function cannot be deleted", func(f *rbFx) {
			f.lam.RejectNext("DeleteFunction", &lambdatypes.InvalidParameterValueException{Message: aws.String("no")})
		}, model.BlockAWSError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRBFx(t, "a")
			f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "c": model.ClassCreate})
			f.recordBaseline("a", "1", model.TrafficLow)
			f.moveToGreen("a", model.StepConfirmed)
			f.createLate("c")
			f.block()
			tc.inject(f)
			res, err := f.rollback("exec-2")
			var blocked *RollbackBlockedError
			if !errors.As(err, &blocked) || blocked.Reason != tc.wantBlock {
				t.Fatalf("first run: err = %v, want blocked %s", err, tc.wantBlock)
			}
			if res.BlockReason != tc.wantBlock {
				t.Fatalf("result = %+v", res)
			}
			if op := f.op(); op.Status != model.OpBlocked || op.Direction != model.DirectionRollback || op.BlockReason != tc.wantBlock {
				t.Fatalf("OP = %s/%s/%s, want BLOCKED/ROLLBACK/%s: the direction never goes back", op.Status, op.Direction, op.BlockReason, tc.wantBlock)
			}
			if s := f.state(); s.Availability != model.AvailabilityBlocked || s.Generation != 1 {
				t.Fatalf("STATE = %+v, want BLOCKED at generation 1", s)
			}
			// The next process takes the turn and finishes what the first left.
			res, err = f.rollbackAs(f.nextTurn(4900, 4901))
			if err != nil {
				t.Fatalf("second run: %v", err)
			}
			f.requireClosed(t, res)
			if !res.Resumed {
				t.Fatal("the second run must say it finished a rollback that had been cut")
			}
			if f.aliasVersion("a") != "1" || f.exists("c") {
				t.Fatalf("alias a = %s, c exists = %v", f.aliasVersion("a"), f.exists("c"))
			}
		})
	}
}

func TestRollbackAnswerLostIsResolvedWithoutBlocking(t *testing.T) {
	f := blockedDeploy(t)
	f.lam.LoseResponse("UpdateAlias", 1) // applied, answer lost
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	for _, k := range []string{"a", "b"} {
		if f.aliasVersion(k) != "1" {
			t.Fatalf("alias %s = %s", k, f.aliasVersion(k))
		}
	}
	_ = lambda.UpdateAliasInput{}
}

// The restore of an alias was written and CONFIRMED but its validation never was (a cut between the
// two): rollback finds the alias already back and still validates it before it closes.
func TestRollbackValidatesAnAliasThatIsAlreadyBack(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	// The restore, by a process that died before validating.
	if _, err := f.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(rbName("a")), Name: aws.String("live"), FunctionVersion: aws.String("1")}); err != nil {
		t.Fatal(err)
	}
	f.step(model.StepUpdateAlias, model.StepConfirmed, map[string]any{"alias": "live", "blue": "", "from": "2", "function": rbName("a"), "greenPercent": 100, "version": "1"})
	f.block()
	moves := f.lam.CallCount("UpdateAlias")
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if f.lam.CallCount("UpdateAlias") != moves {
		t.Fatal("the alias was already back: it must not be moved again")
	}
	var validated bool
	for _, s := range f.steps() {
		if s.Kind == model.StepValidateService && s.Status == model.StepConfirmed {
			validated = true
		}
	}
	if !validated {
		t.Fatal("rollback closed on an alias it never validated")
	}
}

func TestRollbackLostLeaseBlocksLeaseLost(t *testing.T) {
	for _, err := range []error{ErrRollbackLease, store.ErrLeaseLost, store.ErrLeaseExpired} {
		if got := rollbackBlockReason(fmt.Errorf("x: %w", err)); got != model.BlockLeaseLost {
			t.Fatalf("block reason of %v = %s, want LEASE_LOST", err, got)
		}
	}
}
