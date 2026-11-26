package recover

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Step.Function (contract-14): a pending step is resolved by the function the ledger row names,
// never by the function its desired value names (UPDATE_CODE does not even have one), so two
// functions with the SAME desired value are told apart.

// twoFunctionsSameCode: a and b, each with its own UPDATE_CODE step carrying the SAME desired
// value. a's is CONFIRMED; b's was cut (left in status).
func twoFunctionsSameCode(t *testing.T, status model.StepStatus, sha string) (f *rbFx, pending int64, confirmed int64) {
	t.Helper()
	f = newRBFx(t, "a", "b")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "b": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.recordBaseline("b", "1", model.TrafficLow)
	desired := map[string]any{"codeSha256": sha}
	confirmed = f.stepFn(model.StepUpdateCode, model.StepConfirmed, desired, rbName("a"))
	pending = f.stepFn(model.StepUpdateCode, status, desired, rbName("b"))
	f.block()
	return f, pending, confirmed
}

func TestRollbackResolvesAPendingUpdateCodeByStepFunctionNotByDesired(t *testing.T) {
	for _, status := range []model.StepStatus{model.StepIntent, model.StepUnknown} {
		// The hash of the code the deploy wanted for both. Computed on a scratch fixture of the same
		// shape: the fake derives it from the bytes.
		sha := newRBFx(t, "a").setCode("a", "deployed-code")
		t.Run(string(status)+"/b has the code: CONFIRMED, a untouched", func(t *testing.T) {
			f, seq, other := twoFunctionsSameCode(t, status, sha)
			aSHA, aAlias := f.latestSHA("a"), f.aliasVersion("a")
			if aSHA == sha {
				t.Fatal("fixture: a must not have the wanted code, or the test cannot tell the functions apart")
			}
			f.setCode("b", "deployed-code")
			before, writes := f.stepRow(other), f.lam.CallCount("UpdateFunctionCode")
			res, err := f.rollback("exec-2")
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			f.requireClosed(t, res)
			if got := f.stepRow(seq); got.Status != model.StepConfirmed || got.Function != rbName("b") || !strings.Contains(got.Result, sha) {
				t.Fatalf("pending step = %s %q fn=%q, want CONFIRMED by b's own code with the measured result", got.Status, got.Result, got.Function)
			}
			if after := f.stepRow(other); after.Revision != before.Revision || after.Status != before.Status {
				t.Fatalf("the step of a was rewritten (%+v -> %+v): the other function must be untouched", before, after)
			}
			if f.latestSHA("a") != aSHA || f.aliasVersion("a") != aAlias || f.lam.CallCount("UpdateFunctionCode") != writes {
				t.Fatal("rollback changed function a, which the pending step is not about")
			}
		})
		t.Run(string(status)+"/only a has the code: b's step is FAILED, never CONFIRMED by a", func(t *testing.T) {
			f, seq, _ := twoFunctionsSameCode(t, status, sha)
			f.setCode("a", "deployed-code") // a has the wanted code, b does not
			res, err := f.rollback("exec-2")
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			f.requireClosed(t, res)
			if got := f.stepRow(seq); got.Status != model.StepFailed {
				t.Fatalf("pending step of b = %s, want FAILED: b does not have the code (a does, and it is not the function of the step)", got.Status)
			}
		})
	}
}

// Two functions with the same alias move (same alias, version, blue) cut in the UPDATE_ALIAS of one:
// only that function is restored.
func TestRollbackRestoresOnlyTheFunctionOfTheCutAliasMove(t *testing.T) {
	f := newRBFx(t, "a", "b")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "b": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.recordBaseline("b", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	// b: its alias did not move and its step was cut INTENT.
	f.green("b", model.StepIntent, false)
	seq := f.seq
	f.block()
	if f.aliasVersion("b") != "1" {
		t.Fatal("fixture: b must be on its previous version")
	}
	moves := f.lam.CallCount("UpdateAlias")
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if n := f.lam.CallCount("UpdateAlias"); n != moves+1 {
		t.Fatalf("UpdateAlias called %d times by the rollback, want exactly 1 (a's): b never moved", n-moves)
	}
	if f.aliasVersion("a") != "1" {
		t.Fatalf("a serves %s, want the previous version (its move was confirmed)", f.aliasVersion("a"))
	}
	if got := f.stepRow(seq); got.Status != model.StepFailed {
		t.Fatalf("b's move = %s, want FAILED (verified not applied)", got.Status)
	}
}

func TestRollbackRefusesAStepOfAFunctionKindWithNoFunction(t *testing.T) {
	cases := []struct {
		name   string
		kind   model.StepKind
		status model.StepStatus
	}{
		{"pending UPDATE_CODE", model.StepUpdateCode, model.StepIntent},
		{"pending PUBLISH_VERSION", model.StepPublishVersion, model.StepUnknown},
		{"pending CREATE_FUNCTION", model.StepCreateFunction, model.StepIntent},
		{"pending UPDATE_ALIAS", model.StepUpdateAlias, model.StepIntent},
		{"pending DELETE_FUNCTION", model.StepDeleteFunction, model.StepUnknown},
		{"pending UPDATE_UNPUBLISHED_FIELD", model.StepUpdateUnpublishedField, model.StepIntent},
		{"confirmed UPDATE_ALIAS", model.StepUpdateAlias, model.StepConfirmed},
		{"confirmed CREATE_FUNCTION", model.StepCreateFunction, model.StepConfirmed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRBFx(t, "a")
			f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
			f.recordBaseline("a", "1", model.TrafficLow)
			// The desired value DOES name a function: it must not be used to fill the gap.
			f.stepFn(tc.kind, tc.status, map[string]any{"function": rbName("a"), "alias": "live", "version": "2", "codeSha256": "x", "mode": "after_validation", "field": "reserved_concurrency"}, "")
			f.block()
			writes := f.db.writes.Load()
			_, err := f.rollback("exec-2")
			if !errors.Is(err, ErrRollbackPending) || !strings.Contains(err.Error(), "no function") {
				t.Fatalf("err = %v, want ErrRollbackPending saying the step records no function", err)
			}
			f.requireUntouched(t, writes)
		})
	}
}

func TestRollbackResolvesAPendingPublishVersionByStepFunction(t *testing.T) {
	t.Run("a new version exists: CONFIRMED with it as the result", func(t *testing.T) {
		f := newRBFx(t, "a", "b")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "b": model.ClassCodeOnly})
		f.recordBaseline("a", "1", model.TrafficLow)
		f.recordBaseline("b", "1", model.TrafficLow)
		f.setCode("b", "v2")
		pub, err := f.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(rbName("b"))})
		if err != nil {
			t.Fatal(err)
		}
		seq := f.stepFn(model.StepPublishVersion, model.StepIntent, map[string]any{"sha": "same"}, rbName("b"))
		f.block()
		res, err := f.rollback("exec-2")
		if err != nil {
			t.Fatalf("rollback: %v", err)
		}
		f.requireClosed(t, res)
		if got := f.stepRow(seq); got.Status != model.StepConfirmed || !strings.Contains(got.Result, aws.ToString(pub.Version)) {
			t.Fatalf("step = %s %q, want CONFIRMED with version %s", got.Status, got.Result, aws.ToString(pub.Version))
		}
	})
	t.Run("only the other function published: FAILED", func(t *testing.T) {
		f := newRBFx(t, "a", "b")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "b": model.ClassCodeOnly})
		f.recordBaseline("a", "1", model.TrafficLow)
		f.recordBaseline("b", "1", model.TrafficLow)
		f.setCode("a", "v2")
		if _, err := f.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(rbName("a"))}); err != nil {
			t.Fatal(err)
		}
		seq := f.stepFn(model.StepPublishVersion, model.StepIntent, map[string]any{"sha": "same"}, rbName("b"))
		f.block()
		res, err := f.rollback("exec-2")
		if err != nil {
			t.Fatalf("rollback: %v", err)
		}
		f.requireClosed(t, res)
		if got := f.stepRow(seq); got.Status != model.StepFailed {
			t.Fatalf("step = %s, want FAILED: b published nothing (a did)", got.Status)
		}
	})
}

func TestRollbackResolvesAPendingCreateFunctionByStepFunction(t *testing.T) {
	t.Run("exists with the recorded code: CONFIRMED, then deleted by the rollback", func(t *testing.T) {
		f := newRBFx(t, "a")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
		f.recordBaseline("a", "1", model.TrafficLow)
		f.createFn("n")
		sha := f.latestSHA("n")
		seq := f.stepFn(model.StepCreateFunction, model.StepIntent, map[string]any{"function": rbName("n"), "codeSha256": sha, "runtime": "provided.al2023"}, rbName("n"))
		f.block()
		res, err := f.rollback("exec-2")
		if err != nil {
			t.Fatalf("rollback: %v", err)
		}
		f.requireClosed(t, res)
		if got := f.stepRow(seq); got.Status != model.StepConfirmed {
			t.Fatalf("create = %s, want CONFIRMED by the verify", got.Status)
		}
		if f.exists("n") {
			t.Fatal("the function the deploy created is still there")
		}
	})
	t.Run("does not exist: FAILED, nothing to delete", func(t *testing.T) {
		f := newRBFx(t, "a")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
		f.recordBaseline("a", "1", model.TrafficLow)
		seq := f.stepFn(model.StepCreateFunction, model.StepUnknown, map[string]any{"function": rbName("n"), "codeSha256": "x", "runtime": "provided.al2023"}, rbName("n"))
		f.block()
		res, err := f.rollback("exec-2")
		if err != nil {
			t.Fatalf("rollback: %v", err)
		}
		f.requireClosed(t, res)
		if got := f.stepRow(seq); got.Status != model.StepFailed {
			t.Fatalf("create = %s, want FAILED", got.Status)
		}
	})
	t.Run("exists with other code, or with no recorded hash: undecidable, blocks AWS_RESULT_UNKNOWN and nothing is deleted", func(t *testing.T) {
		for name, desired := range map[string]map[string]any{
			"other code": {"function": rbName("n"), "codeSha256": "AAAA", "runtime": "provided.al2023"},
			"no hash":    {"function": rbName("n"), "runtime": "provided.al2023"},
		} {
			t.Run(name, func(t *testing.T) {
				f := newRBFx(t, "a")
				f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
				f.recordBaseline("a", "1", model.TrafficLow)
				f.createFn("n")
				seq := f.stepFn(model.StepCreateFunction, model.StepIntent, desired, rbName("n"))
				f.block()
				_, err := f.rollback("exec-2")
				var blocked *RollbackBlockedError
				if !errors.As(err, &blocked) || blocked.Reason != model.BlockAWSResultUnknown || blocked.Step != seq {
					t.Fatalf("err = %v, want blocked AWS_RESULT_UNKNOWN on step %d", err, seq)
				}
				if got := f.stepRow(seq); got.Status != model.StepIntent {
					t.Fatalf("create = %s, want it left INTENT", got.Status)
				}
				if !f.exists("n") {
					t.Fatal("a function nobody could prove the deploy created was deleted")
				}
			})
		}
	})
}
