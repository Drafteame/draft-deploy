package recover

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// blockedDeploy is the common start: functions a and b, both moved to a new version
// by the deploy that then failed, each with its alias baseline recorded.
func blockedDeploy(t *testing.T) *rbFx { t.Helper(); return blockedDeployWith(t, nil) }

// blockedDeployWith is blockedDeploy with prep applied to the functions before the baseline.
func blockedDeployWith(t *testing.T, prep func(*rbFx)) *rbFx {
	t.Helper()
	f := newRBFxWith(t, prep, "a", "b")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "b": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.recordBaseline("b", "1", model.TrafficWithTraffic)
	f.step(model.StepUpdateCode, model.StepConfirmed, map[string]any{"codeSha256": "x"})
	f.moveToGreen("a", model.StepConfirmed)
	f.moveToGreen("b", model.StepConfirmed)
	f.step(model.StepValidateStage, model.StepFailed, map[string]any{"alias": "live", "function": rbName("b"), "kind": "stage", "version": "2"})
	f.block()
	return f
}

func TestRollbackRestoresEveryAliasAndReportsInReverseOrder(t *testing.T) {
	f := blockedDeploy(t)
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	for _, k := range []string{"a", "b"} {
		if v := f.aliasVersion(k); v != "1" {
			t.Fatalf("alias of %s serves %s, want the baseline version 1", k, v)
		}
	}
	// The restore steps are UPDATE_ALIAS moves back to the baseline version. They run in the pool, so their
	// ledger order is not fixed; the REPORT (res.Restored) keeps the reverse order of the movement.
	var restored []string
	for _, s := range f.steps() {
		var d struct{ Function, Version string }
		if s.Kind == model.StepUpdateAlias && json.Unmarshal([]byte(s.Desired), &d) == nil && d.Version == "1" {
			restored = append(restored, d.Function)
		}
	}
	slices.Sort(restored)
	if !slices.Equal(restored, []string{rbName("a"), rbName("b")}) {
		t.Fatalf("restored = %v, want a and b", restored)
	}
	if !slices.Equal(res.Restored, []string{"svc-dev-b", "svc-dev-a"}) {
		t.Fatalf("Restored = %v", res.Restored)
	}
	// Rollback writes no VALIDATE_SERVICE: the healthcheck is informative and step-less, and
	// nothing validates BEFORE the move.
	for _, st := range f.steps() {
		if st.Kind == model.StepValidateService || st.Kind == model.StepPreflight {
			t.Fatalf("rollback wrote a %s step", st.Kind)
		}
	}
	if op := f.op(); op.BlockReason != "" || op.BlockedStep != 0 {
		t.Fatalf("a closed rollback keeps no block: %+v", op)
	}
}

func TestRollbackReadsTheAliasBaselineFromTheLedger(t *testing.T) {
	f := blockedDeploy(t)
	// Someone published more versions after the deploy: recomputing "the version before"
	// from AWS would be wrong. The FUNCTION row says 1 and rollback goes there.
	for range 3 {
		if _, err := f.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(rbName("a"))}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.rollback("exec-2"); err != nil {
		t.Fatal(err)
	}
	if v := f.aliasVersion("a"); v != "1" {
		t.Fatalf("alias serves %s, want 1 (the baseline recorded in the FUNCTION row)", v)
	}
}

func TestRollbackRefusesAnAliasBaselineThatWasNeverRecorded(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.moveToGreen("a", model.StepConfirmed) // no recordBaseline: the row has no BlueVersion
	f.block()
	_, err := f.rollback("exec-2")
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockManualIntervention {
		t.Fatalf("err = %v, want blocked MANUAL_INTERVENTION", err)
	}
	if v := f.aliasVersion("a"); v != "2" {
		t.Fatalf("alias serves %s: without a recorded baseline nothing is guessed", v)
	}
	if s := f.state(); s.Availability != model.AvailabilityBlocked || s.Generation != 1 {
		t.Fatalf("STATE = %+v, want BLOCKED at generation 1", s)
	}
}

func TestRollbackRefusesAnAliasSomeoneElseMoved(t *testing.T) {
	f := blockedDeploy(t)
	if _, err := f.lam.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(rbName("a")), ZipFile: []byte("someone-else")}); err != nil {
		t.Fatal(err)
	}
	pub, err := f.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(rbName("a"))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(rbName("a")), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
		t.Fatal(err)
	}
	_, err = f.rollback("exec-2")
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockManualIntervention || !strings.Contains(err.Error(), "someone moved it") {
		t.Fatalf("err = %v, want MANUAL_INTERVENTION naming the alias someone moved", err)
	}
	if v := f.aliasVersion("a"); v != aws.ToString(pub.Version) {
		t.Fatalf("alias a serves %s: rollback must not overwrite a move it does not know", v)
	}
	if s := f.state(); s.Availability != model.AvailabilityBlocked {
		t.Fatalf("STATE = %+v, want BLOCKED", s)
	}
}

// --- refusals: nothing is written ------------------------------------------

func TestRollbackRefusesAnOpThatIsNotOpen(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status model.OpStatus
		kind   model.OpKind
		want   error
		words  string
	}{
		{"failed", model.OpFailed, model.OpKindDeploy, ErrRollbackFinal, "without changing traffic"},
		{"succeeded", model.OpSucceeded, model.OpKindDeploy, ErrRollbackFinal, "already SUCCEEDED"},
		{"rolled back", model.OpRolledBack, model.OpKindDeploy, ErrRollbackFinal, "already ROLLED_BACK"},
		{"cancelled", model.OpCancelled, model.OpKindDeploy, ErrRollbackFinal, "already CANCELLED"},
		{"adopted", model.OpAdopted, model.OpKindDeploy, ErrRollbackFinal, "already ADOPTED"},
		{"adopt op", model.OpBlocked, model.OpKindAdopt, ErrRollbackNotDeploy, "ADOPT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRBFx(t, "a")
			f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
			if tc.status.IsFinal() {
				// A final op keeps pointing at no one: STATE can still name it (an inconsistent
				// row): rollback must refuse on the op, not trust STATE.
				if err := f.old.Transact(t.Context(), store.UpdateRow(model.Key{PK: rbPK, SK: model.OpSK(rbOp)}, 1, []store.Change{store.Set("status", tc.status)})); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := f.old.Transact(t.Context(), store.UpdateRow(model.Key{PK: rbPK, SK: model.OpSK(rbOp)}, 1, []store.Change{store.Set("status", tc.status), store.Set("kind", tc.kind)})); err != nil {
					t.Fatal(err)
				}
			}
			f.expire(awsapi.RunCompleted)
			writes, moves := f.db.writes.Load(), f.lam.CallCount("UpdateAlias")
			_, err := f.rollback("exec-2")
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.words) {
				t.Fatalf("err = %v, want %v mentioning %q", err, tc.want, tc.words)
			}
			f.requireUntouched(t, writes)
			if n := f.lam.CallCount("UpdateAlias"); n != moves {
				t.Fatalf("UpdateAlias called %d times by a refused rollback", n-moves)
			}
		})
	}
}

func TestRollbackOfAFailedOpSaysThereIsNothingToRevert(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	if err := f.old.Transact(t.Context(), store.UpdateRow(model.Key{PK: rbPK, SK: model.OpSK(rbOp)}, 1, []store.Change{store.Set("status", model.OpFailed), store.Set("failReason", model.FailVerifiedNotApplied)})); err != nil {
		t.Fatal(err)
	}
	_, err := f.rollback("exec-2")
	var fe *FinalOpError
	if !errors.As(err, &fe) || fe.Status != model.OpFailed {
		t.Fatalf("err = %v, want *FinalOpError FAILED", err)
	}
	for _, want := range []string{"FAILED", "no alias moved", "nothing to roll back", "run a new deploy"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("message %q lacks %q", err, want)
		}
	}
}

func TestRollbackWithNoOpenOperation(t *testing.T) {
	f := newRBFx(t, "a")
	_, err := f.rollback("exec-2")
	if !errors.Is(err, ErrNothingToRollback) {
		t.Fatalf("err = %v, want ErrNothingToRollback", err)
	}
}

func TestRollbackOfAnInterruptedOnboardingPointsAtResume(t *testing.T) {
	f := newRBFx(t, "a")
	// STATE reserved by an onboarding that died: BUSY, op-0, generation 0, no OP row.
	if _, err := f.st.Acquire(t.Context(), rbPK, f.owner("exec-onb"), 1, "op-0"); err != nil {
		t.Fatal(err)
	}
	f.expire(awsapi.RunCompleted)
	_, err := f.rollback("exec-2")
	if !errors.Is(err, ErrNothingToRollback) || !strings.Contains(err.Error(), "resume") {
		t.Fatalf("err = %v, want nothing to roll back, pointing at resume", err)
	}
}

func TestRollbackOnAStaleBaseGenerationIsRefused(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	if err := f.old.Transact(t.Context(), store.UpdateRow(model.Key{PK: rbPK, SK: model.OpSK(rbOp)}, 1, []store.Change{store.Set("baseGeneration", int64(0))})); err != nil {
		t.Fatal(err)
	}
	f.expire(awsapi.RunCompleted)
	if _, err := f.rollback("exec-2"); !errors.Is(err, ErrRollbackStale) || errors.Is(err, ErrRollbackNotDeploy) || !strings.Contains(err.Error(), "adopt") {
		t.Fatalf("err = %v, want ErrRollbackStale (not NotDeploy) pointing at adopt", err)
	}
}

func TestRollbackInputValidation(t *testing.T) {
	f := newRBFx(t, "a")
	for name, mut := range map[string]func(*RollbackInput){
		"no service": func(in *RollbackInput) { in.Service = "" },
		"no owner":   func(in *RollbackInput) { in.Owner = store.Owner{} },
		"bad repo":   func(in *RollbackInput) { in.Repo = "a/b/c" },
	} {
		in := f.input("exec-2")
		mut(&in)
		if _, err := Rollback(t.Context(), f.deps(), in); !errors.Is(err, ErrRollbackInput) {
			t.Fatalf("%s: err = %v, want ErrRollbackInput", name, err)
		}
	}
	d := f.deps()
	d.Clients.Lambda = nil
	if _, err := Rollback(t.Context(), d, f.input("exec-2")); !errors.Is(err, ErrRollbackInput) {
		t.Fatalf("no Lambda client: err = %v", err)
	}
}

// --- the lease ---------------------------------------------------------------

func TestRollbackDoesNotTakeALiveLeaseNorARunThatIsStillGoing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(f *rbFx)
		wantIs error
	}{
		{"lease not expired", func(f *rbFx) { f.gh.SetRun(rbRepo, 4821, 1, awsapi.RunCompleted); f.clk.Advance(-store.LeaseDuration) }, ErrLeaseNotExpired},
		{"run still in progress", func(f *rbFx) { f.gh.SetRun(rbRepo, 4821, 1, awsapi.RunInProgress); f.gh.SetCancelCompletes(false) }, ErrRunStillActive},
		{"GitHub does not answer", func(f *rbFx) { f.gh.SetError(errors.New("github down")) }, ErrCannotConfirm},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := blockedDeploy(t)
			tc.setup(f)
			writes, moves := f.db.writes.Load(), f.lam.CallCount("UpdateAlias")
			_, err := f.rollback("exec-2")
			if !errors.Is(err, ErrRollbackBusy) || !errors.Is(err, tc.wantIs) {
				t.Fatalf("err = %v, want busy wrapping %v", err, tc.wantIs)
			}
			f.requireUntouched(t, writes)
			if n := f.lam.CallCount("UpdateAlias"); n != moves {
				t.Fatalf("AWS was changed (%d new UpdateAlias) by a rollback that did not hold the lease", n-moves)
			}
			if v := f.aliasVersion("a"); v != "2" {
				t.Fatalf("alias a = %s, want it untouched", v)
			}
		})
	}
}

func TestRollbackTakesTheTurnAndRecordsIt(t *testing.T) {
	f := blockedDeploy(t)
	if _, err := f.rollback("exec-2"); err != nil {
		t.Fatal(err)
	}
	var takeover *model.Step
	for _, s := range f.steps() {
		if s.Kind == model.StepTakeover {
			s := s
			takeover = &s
		}
	}
	if takeover == nil || takeover.PreviousOwner != f.old.Owner || !strings.Contains(takeover.ConfirmedBy, "4821/1") {
		t.Fatalf("TAKEOVER step = %+v, want the previous owner and the run GitHub confirmed", takeover)
	}
	for _, s := range f.steps() {
		if s.Kind == model.StepUpdateAlias && s.LeaseEpoch == f.old.Epoch && strings.Contains(s.Desired, `"version":"1"`) {
			t.Fatalf("a restore step was written under the old epoch: %+v", s)
		}
	}
}

func TestRollbackWritesAreFencedByTheLease(t *testing.T) {
	f := blockedDeploy(t)
	// Another process takes the turn right after rollback did: the next write of rollback is
	// refused by the fence and AWS is not changed any more.
	rival := f.owner("exec-rival")
	d := f.deps()
	hooked := &rbHookLambda{Lambda: f.lam}
	hooked.before = func() {
		if f.state().LeaseOwner != f.owner("exec-2").Name {
			return
		}
		f.clk.Advance(store.LeaseDuration + time.Second)
		if _, err := f.st.TakeOver(t.Context(), rbPK, rival); err != nil {
			t.Error(err)
		}
		hooked.before = nil
	}
	d.Clients.Lambda = hooked
	moves := f.lam.CallCount("UpdateAlias")
	in := f.input("exec-2")
	in.Concurrency = 1 // the hook fires once and counts calls after it: one worker keeps that order exact
	_, err := Rollback(t.Context(), d, in)
	if err == nil {
		t.Fatal("rollback went on after another process took the turn")
	}
	if n := f.lam.CallCount("UpdateAlias"); n != moves {
		t.Fatalf("UpdateAlias called %d times after the lease was lost", n-moves)
	}
	if s := f.state(); s.LeaseOwner != rival.Name {
		t.Fatalf("lease owner = %q, want the rival %q", s.LeaseOwner, rival.Name)
	}
}

// rbHookLambda runs a hook before a read of a version (the first thing a move does).
type rbHookLambda struct {
	*fakes.Lambda
	before func()
}

func (h *rbHookLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	if h.before != nil && in.Qualifier != nil {
		h.before()
	}
	return h.Lambda.GetFunction(ctx, in, o...)
}

// The rollback's final check reads the alias right after the move, and AWS can still show the version
// the deploy had served: the re-reads settle on the baseline version and the rollback closes.
func TestRollbackSettlesAStaleAliasReadAfterTheMove(t *testing.T) {
	f := blockedDeploy(t)
	f.staleReads(2)
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	for _, k := range []string{"a", "b"} {
		if v := f.aliasVersion(k); v != "1" {
			t.Fatalf("alias of %s serves %s, want the baseline version 1", k, v)
		}
	}
}

// The alias of each function has provisioned concurrency, so the rollback's move re-provisions it and
// the routing between the two versions shows for a few reads: the close waits for it to settle.
func TestRollbackSettlesTheRoutingOfAProvisionedMove(t *testing.T) {
	f := blockedDeployWith(t, provisionAll)
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	for _, k := range []string{"a", "b"} {
		if v := f.aliasVersion(k); v != "1" {
			t.Fatalf("alias of %s serves %s, want the baseline version 1", k, v)
		}
	}
}
