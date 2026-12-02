package recover

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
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

// renewCheckClock is the clock of the work: every wait of the close (provisionedWait) checks that the
// lease renewal really renewed once two lease-minutes of virtual time passed with none. The virtual
// clock is shared with the renewal goroutine, which only needs real time to run: that makes the test
// deterministic.
type renewCheckClock struct {
	*rbClock
	t         *testing.T
	updates   *atomic.Int64
	closeWait atomic.Int64
	seen      atomic.Int64
	lastAt    time.Time
}

func (c *renewCheckClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := c.rbClock.Sleep(ctx, d); err != nil {
		return err
	}
	if d != provisionedWait {
		return nil
	}
	c.closeWait.Add(1)
	if n := c.updates.Load(); n != c.seen.Load() {
		c.seen.Store(n)
		c.lastAt = c.Now()
		return nil
	}
	if c.Now().Sub(c.lastAt) >= 2*time.Minute {
		// The renewal sleeps on the VIRTUAL clock (rbClock.waitFor), which only moves when the work
		// moves it, and the work is parked here. A renewal goroutine that started its sleep after
		// part of the idle time had already passed would wait for virtual time nobody advances (it
		// deadlocks with this check on one CPU). So give it virtual time, one second at a time, up to
		// a renewal period (store.RenewEvery) plus a margin, yielding in real time after each step:
		// a live renewal then renews within the budget, a stopped one never does. The lease stays
		// held: it was last renewed at most 5 minutes - 2 minutes - 90 s ago, far above the margin.
		for i := 0; i < int((store.RenewEvery+30*time.Second)/time.Second) && c.updates.Load() == c.seen.Load(); i++ {
			c.Advance(time.Second)
			for j := 0; j < 20 && c.updates.Load() == c.seen.Load(); j++ {
				time.Sleep(100 * time.Microsecond)
			}
		}
		if c.updates.Load() == c.seen.Load() {
			c.t.Error("no lease renewal in the wait of the close: the renewal is not alive")
			return context.Canceled
		}
	}
	return nil
}

// The lease renewal stays ALIVE during the wait of the close: the wait for a PC that is IN_PROGRESS
// lasts longer than the lease (5 minutes) and only the renewals keep it. The renewal stops after the
// baseline is written, right before Close, so the lease is still held there.
func TestRollbackCloseRenewsTheLeaseWhileItWaitsForTheProvisionedConcurrency(t *testing.T) {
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
	f.lam.SetProvisionedReadyAfter(60) // reads that report IN_PROGRESS after each move: 60 waits of 10 s
	f.moveToGreen("a", model.StepConfirmed)
	f.step(model.StepValidateStage, model.StepFailed, map[string]any{"alias": "live", "function": rbName("a"), "kind": "stage", "version": "2"})
	f.block()

	d := f.deps()
	c := &renewCheckClock{rbClock: f.clk, t: t, updates: &f.db.updates, lastAt: f.clk.Now()}
	d.Clock = c
	res, err := Rollback(t.Context(), d, f.input("exec-2"))
	if err != nil {
		t.Fatalf("rollback: %v: the lease was not held at Close", err)
	}
	f.requireClosed(t, res)
	if waited := time.Duration(c.closeWait.Load()) * provisionedWait; waited <= store.LeaseDuration {
		t.Fatalf("the close waited %s, not longer than the lease (%s): the scenario proves nothing", waited, store.LeaseDuration)
	}
	if c.seen.Load() == 0 {
		t.Fatal("no renewal was seen during the wait of the close")
	}
}
