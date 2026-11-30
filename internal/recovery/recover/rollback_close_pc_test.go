package recover

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
)

// The rollback moves an alias that has provisioned concurrency back to the previous
// version, so AWS re-provisions it (IN_PROGRESS for about 3 minutes) and only when it
// is READY do the RevisionIds of the alias and of both versions settle. The close
// waits for that before it observes: the baseline of generation + 1 must hold the
// RevisionIds the next deploy will find, or L3 would read them as drift.
func TestRollbackCloseWaitsForTheProvisionedConcurrencyOfTheRestoredAlias(t *testing.T) {
	f := newRBFxWith(t, func(f *rbFx) {
		f.lam.SetProvisionedReadyAfter(0)
		if _, err := f.lam.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
			FunctionName: aws.String(rbName("a")), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(2)}); err != nil {
			t.Fatal(err)
		}
	}, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.step(model.StepUpdateCode, model.StepConfirmed, map[string]any{"codeSha256": "x"})
	f.lam.SetProvisionedReadyAfter(3) // the reads that report IN_PROGRESS after each move
	f.moveToGreen("a", model.StepConfirmed)
	f.step(model.StepValidateStage, model.StepFailed, map[string]any{"alias": "live", "function": rbName("a"), "kind": "stage", "version": "2"})
	f.block()

	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	st := f.state()
	doc, err := f.bl.Get(t.Context(), "svc", "dev", baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	got := doc.Snapshot.Functions["a"]
	if got.ProvisionedStatus != "READY" {
		t.Fatalf("baseline provisioned status = %q, want READY", got.ProvisionedStatus)
	}
	now, err := observe.Observe(t.Context(), f.lam, "live", []observe.Target{{Key: "a", Name: rbName("a")}})
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Functions["a"].Published.RevisionID; got.Published.RevisionID != want || want == "" {
		t.Fatalf("baseline RevisionId = %q, AWS after READY has %q: the baseline is stale", got.Published.RevisionID, want)
	}
}

// A provisioned concurrency that never leaves IN_PROGRESS does not close the rollback
// and the wait is bounded: a person decides.
func TestRollbackCloseGivesUpWhenTheProvisionedConcurrencyNeverSettles(t *testing.T) {
	f := newRBFxWith(t, func(f *rbFx) {
		f.lam.SetProvisionedReadyAfter(0)
		if _, err := f.lam.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
			FunctionName: aws.String(rbName("a")), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(2)}); err != nil {
			t.Fatal(err)
		}
	}, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.step(model.StepUpdateCode, model.StepConfirmed, map[string]any{"codeSha256": "x"})
	f.lam.SetProvisionedReadyAfter(1_000_000)
	f.moveToGreen("a", model.StepConfirmed)
	f.step(model.StepValidateStage, model.StepFailed, map[string]any{"alias": "live", "function": rbName("a"), "kind": "stage", "version": "2"})
	f.block()

	reads := f.lam.CallCount("GetProvisionedConcurrencyConfig")
	_, err := f.rollback("exec-2")
	if err == nil {
		t.Fatal("the rollback closed with the provisioned concurrency IN_PROGRESS")
	}
	if n := f.lam.CallCount("GetProvisionedConcurrencyConfig") - reads; n > provisionedTries+10 {
		t.Fatalf("%d reads of the provisioned concurrency: the wait is not bounded", n)
	}
	if st := f.state(); st.Generation != 1 {
		t.Fatalf("closed anyway: %+v", st)
	}
}

// A function WITHOUT provisioned concurrency never waits in the close of a rollback: nothing sleeps
// and the observation is not repeated. The wait is only for a PC that is IN_PROGRESS, not for every
// existing function.
func TestRollbackCloseDoesNotWaitForAFunctionWithoutProvisionedConcurrency(t *testing.T) {
	f := blockedDeploy(t)
	d := f.deps()
	d.Clock = &noSleepClock{rbClock: f.clk, t: t} // fails the test on any Sleep
	reads := f.lam.CallCount("GetProvisionedConcurrencyConfig")
	res, err := Rollback(t.Context(), d, f.input("exec-2"))
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	// EXACT: the close makes ONE observation of the functions and does not repeat it. The baseline is
	// one direct observation of the same functions: every extra observation or wait adds reads.
	n := f.lam.CallCount("GetProvisionedConcurrencyConfig") - reads
	r0 := f.lam.CallCount("GetProvisionedConcurrencyConfig")
	if _, err := observe.Observe(t.Context(), f.lam, "live", []observe.Target{{Key: "a", Name: rbName("a")}, {Key: "b", Name: rbName("b")}}); err != nil {
		t.Fatal(err)
	}
	perObservation := f.lam.CallCount("GetProvisionedConcurrencyConfig") - r0
	if perObservation == 0 {
		t.Fatal("an observation does not read the provisioned concurrency: the baseline is meaningless")
	}
	if n != perObservation {
		t.Fatalf("%d reads of the provisioned concurrency, want exactly %d (one observation): the close observed again", n, perObservation)
	}
}
