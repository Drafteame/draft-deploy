package recover

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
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
	t.Run("recorded hex of the ZIP, Lambda reports base64: CONFIRMED, then deleted by the rollback", func(t *testing.T) {
		f := newRBFx(t, "a")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
		f.recordBaseline("a", "1", model.TrafficLow)
		f.createFn("n")
		sum := sha256.Sum256([]byte("code-n"))
		if got := f.latestSHA("n"); got != base64.StdEncoding.EncodeToString(sum[:]) {
			t.Fatalf("the fake reports %q, want the base64 of the ZIP digest", got)
		}
		seq := f.stepFn(model.StepCreateFunction, model.StepIntent, map[string]any{"function": rbName("n"), "codeSha256": hex.EncodeToString(sum[:]), "runtime": "provided.al2023"}, rbName("n"))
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
	t.Run("recorded hex of other bytes: undecidable, nothing is deleted", func(t *testing.T) {
		f := newRBFx(t, "a")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
		f.recordBaseline("a", "1", model.TrafficLow)
		f.createFn("n")
		sum := sha256.Sum256([]byte("somebody else's code"))
		seq := f.stepFn(model.StepCreateFunction, model.StepIntent, map[string]any{"function": rbName("n"), "codeSha256": hex.EncodeToString(sum[:]), "runtime": "provided.al2023"}, rbName("n"))
		f.block()
		_, err := f.rollback("exec-2")
		var blocked *RollbackBlockedError
		if !errors.As(err, &blocked) || blocked.Reason != model.BlockAWSResultUnknown || blocked.Step != seq {
			t.Fatalf("err = %v, want blocked AWS_RESULT_UNKNOWN on step %d", err, seq)
		}
		if !f.exists("n") {
			t.Fatal("a function nobody could prove the deploy created was deleted")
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

// UPDATE_PUBLISHED_CONFIG and ENSURE_IAM left pending are closed FAILED WITHOUT reading AWS: they change no traffic and
// rollback does not revert them. The row and the report say so.
func TestRollbackClosesAPendingConfigOrIAMStepSupersededWithoutReadingAWS(t *testing.T) {
	for _, kind := range []model.StepKind{model.StepUpdatePublishedConfig, model.StepEnsureIAM} {
		for _, status := range []model.StepStatus{model.StepIntent, model.StepUnknown} {
			t.Run(string(kind)+"/"+string(status), func(t *testing.T) {
				f := newRBFx(t, "a")
				f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
				f.recordBaseline("a", "1", model.TrafficLow)
				f.moveToGreen("a", model.StepConfirmed)
				seq := f.stepFn(kind, status, map[string]any{"runtime": "provided.al2023"}, map[bool]string{true: rbName("a"), false: ""}[kind == model.StepUpdatePublishedConfig])
				f.block()
				res, err := f.rollback("exec-2")
				if err != nil {
					t.Fatalf("rollback: %v", err)
				}
				f.requireClosed(t, res)
				if f.aliasVersion("a") != "1" {
					t.Fatalf("alias serves %s, want the previous version", f.aliasVersion("a"))
				}
				row := f.stepRow(seq)
				if row.Status != model.StepFailed || row.Result != supersededResult {
					t.Fatalf("step = %s %q, want FAILED marked %q", row.Status, row.Result, supersededResult)
				}
				var warned bool
				for _, w := range res.Warnings {
					warned = warned || (strings.Contains(w, string(kind)) && strings.Contains(w, supersededResult))
				}
				if !warned {
					t.Fatalf("warnings = %v, want one about the superseded %s", res.Warnings, kind)
				}
			})
		}
	}
}

// A SYNC_TRIGGERS left pending may have added an event source the previous code would receive: rollback refuses
// BEFORE the lease, writes nothing, changes nothing in AWS and leaves the operation FORWARD, so resume still accepts it.
func TestRollbackRefusesAPendingSyncTriggersAndLeavesTheOperationForward(t *testing.T) {
	for _, status := range []model.StepStatus{model.StepIntent, model.StepUnknown} {
		t.Run(string(status), func(t *testing.T) {
			f := newRBFx(t, "a")
			f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
			f.recordBaseline("a", "1", model.TrafficLow)
			f.moveToGreen("a", model.StepConfirmed)
			seq := f.stepFn(model.StepSyncTriggers, status, map[string]any{"mode": "apply", "function": rbName("a")}, rbName("a"))
			f.block()
			before := f.op()
			writes, calls := f.db.writes.Load(), f.lam.CallCount("UpdateAlias")
			_, err := f.rollback("exec-2")
			if !errors.Is(err, ErrRollbackPending) {
				t.Fatalf("err = %v, want ErrRollbackPending", err)
			}
			for _, want := range []string{"event source", "person", "`draft-deploy resume` completes the deploy forward", "`draft-deploy adopt`"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("message %q lacks %q", err.Error(), want)
				}
			}
			f.requireUntouched(t, writes) // zero DynamoDB writes, the lease is still the old owner's
			after := f.op()
			if after.Direction != model.DirectionForward || after.Status != before.Status || after.BlockReason != before.BlockReason || after.Revision != before.Revision {
				t.Fatalf("op = %+v, want it untouched (%+v)", after, before)
			}
			if got := f.stepRow(seq); got.Status != status {
				t.Fatalf("step = %s, want it left %s", got.Status, status)
			}
			if f.lam.CallCount("UpdateAlias") != calls {
				t.Fatal("rollback changed AWS")
			}
			if err := CheckResume(f.state(), after); err != nil {
				t.Fatalf("CheckResume = %v: resume must still accept the operation", err)
			}
		})
	}
}

// A pending UPDATE_CODE that the verify measures NOT applied is closed FAILED by the verify, never marked as superseded.
func TestRollbackDoesNotMarkAVerifiedPendingStepSuperseded(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	seq := f.stepFn(model.StepUpdateCode, model.StepIntent, map[string]any{"codeSha256": "not-the-code"}, rbName("a"))
	f.block()
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if got := f.stepRow(seq); got.Status != model.StepFailed || got.Result != "" {
		t.Fatalf("step = %s %q, want FAILED with no mark", got.Status, got.Result)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, supersededResult) {
			t.Fatalf("warning %q says superseded for a step that was verified", w)
		}
	}
}

// An ErrRollbackPending raised after the turn was taken blocks MANUAL_INTERVENTION, never AWS_ERROR.
func TestRollbackBlocksManualWhenAPendingStepCannotBeBuiltAfterTheTurn(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	seq := f.stepFn(model.StepUpdateCode, model.StepIntent, map[string]any{}, rbName("a")) // no code hash recorded
	f.block()
	_, err := f.rollback("exec-2")
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockManualIntervention || blocked.Step != seq {
		t.Fatalf("err = %v, want blocked MANUAL_INTERVENTION on step %d", err, seq)
	}
	if s := f.state(); s.Availability != model.AvailabilityBlocked {
		t.Fatalf("STATE = %s, want BLOCKED", s.Availability)
	}
}

func TestRollbackRefusesTwoPendingStepsOfTheSameLaneWithoutWriting(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.stepFn(model.StepUpdateCode, model.StepIntent, map[string]any{"codeSha256": "x"}, rbName("a"))
	f.stepFn(model.StepUpdateCode, model.StepUnknown, map[string]any{"codeSha256": "y"}, rbName("a"))
	f.block()
	writes := f.db.writes.Load()
	_, err := f.rollback("exec-2")
	if !errors.Is(err, ErrRollbackPending) || !strings.Contains(err.Error(), "same lane") {
		t.Fatalf("err = %v, want ErrRollbackPending naming the lane with 2 pending steps", err)
	}
	f.requireUntouched(t, writes)
}

// STATE points at a valid baseline of the same service and stage but of ANOTHER generation: restoring to it
// would go back to the wrong state without a sign. The rollback refuses and writes nothing.
func TestRollbackRefusesABaselineOfAnotherGeneration(t *testing.T) {
	for name, gen := range map[string]int64{"newer baseline": 7, "older baseline": 1} {
		t.Run(name, func(t *testing.T) {
			f := newRBFx(t, "a")
			f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
			// newer: STATE is at generation 1 and points at a valid baseline of generation 7.
			// older: the service is at generation 5 (the operation too) and points at the baseline of generation 1.
			changes, ws := []store.Change{}, []store.Write{}
			if gen > 1 {
				ref, err := f.bl.Put(t.Context(), "svc", "dev", gen, f.baseSnap)
				if err != nil {
					t.Fatal(err)
				}
				changes = append(changes, store.Set("baselineRef", ref.URI), store.Set("baselineSha256", ref.SHA256))
			} else {
				op := f.op()
				changes = append(changes, store.Set("generation", int64(5)))
				ws = append(ws, store.UpdateRow(op.Key, op.Revision, []store.Change{store.Set("baseGeneration", int64(5))}))
			}
			if err := f.old.TransactState(t.Context(), changes, nil, ws...); err != nil {
				t.Fatal(err)
			}
			f.block()
			writes := f.db.writes.Load()
			_, err := f.rollback("exec-2")
			if !errors.Is(err, baseline.ErrIntegrity) {
				t.Fatalf("err = %v, want ErrIntegrity", err)
			}
			f.requireUntouched(t, writes)
		})
	}
}
