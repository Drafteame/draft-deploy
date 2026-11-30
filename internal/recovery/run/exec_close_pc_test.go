package run

import (
	"context"
	"errors"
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

// seedServiceWithPC is seedService for a function whose alias already has
// provisioned concurrency (n units, READY): the package that asks for the same value
// plans no provisioned concurrency step, so nothing but the close can wait for the
// re-provisioning that the alias move starts.
func (e *env) seedServiceWithPC(n int32) {
	e.t.Helper()
	e.realSHA = true
	ctx := e.t.Context()
	for _, name := range e.names {
		pub, err := e.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := e.lam.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
			e.t.Fatal(err)
		}
		if _, err := e.lam.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{
			FunctionName: aws.String(name), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(n)}); err != nil {
			e.t.Fatal(err)
		}
	}
	snap, err := e.observe(ctx, "live", e.targets())
	if err != nil {
		e.t.Fatal(err)
	}
	ref, err := e.bl.Put(ctx, rService, rStage, model.OnboardGeneration, snap)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.Do(ctx, store.Create(model.State{
		Key: model.Key{PK: rPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: model.OnboardGeneration,
		BaselineRef: ref.URI, BaselineSHA256: ref.SHA256,
	})); err != nil {
		e.t.Fatal(err)
	}
}

// The alias moves and its provisioned concurrency, unchanged in the package, goes
// IN_PROGRESS again (about 3 minutes on AWS). Nothing in the plan waits for it, so
// the close does: it does not read IN_PROGRESS as a failed deploy, and the baseline it
// writes has the RevisionIds that AWS moves when the PC is READY (the next deploy
// compares against them).
func TestExecuteClosesAfterTheProvisionedConcurrencyOfAMovedAliasIsReady(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.lam.SetProvisionedReadyAfter(0)
	e.seedServiceWithPC(2)
	e.lam.SetProvisionedReadyAfter(3) // reads that report IN_PROGRESS after the move
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("err = %v result %+v", err, res)
	}
	st, err := e.store.GetState(t.Context(), rPK)
	if err != nil || st.Generation != 2 {
		t.Fatalf("state %+v err %v", st, err)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	got := doc.Snapshot.Functions["a"]
	if got.ProvisionedStatus != "READY" {
		t.Fatalf("baseline provisioned status = %q, want READY", got.ProvisionedStatus)
	}
	now, err := e.observe(t.Context(), "live", e.targets())
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Functions["a"].Published.RevisionID; got.Published.RevisionID != want || want == "" {
		t.Fatalf("baseline RevisionId = %q, AWS after READY has %q: the baseline is stale", got.Published.RevisionID, want)
	}
}

// A PC that never leaves IN_PROGRESS does not close either, and says why: the wait is
// bounded.
func TestExecuteDoesNotCloseWhileTheProvisionedConcurrencyStaysInProgress(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.lam.SetProvisionedReadyAfter(0)
	e.seedServiceWithPC(2)
	e.lam.SetProvisionedReadyAfter(100000)
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var be *BlockedError
	var fe *FinalStateError
	if !errors.As(err, &be) || !errors.As(err, &fe) || be.Reason != model.BlockCheckFailed {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if n := e.lam.CallCount("GetProvisionedConcurrencyConfig"); n > provisionedFinalTries+20 {
		t.Fatalf("%d reads of the provisioned concurrency: the wait is not bounded", n)
	}
	if st, _ := e.store.GetState(t.Context(), rPK); st.Generation != 1 {
		t.Fatalf("closed anyway: %+v", st)
	}
}

// The package does NOT ask for provisioned concurrency, but the alias has it and it never leaves
// IN_PROGRESS after the move. checkFinal only compares what the package asks for, so without a
// check of its own the close would write a baseline with IN_PROGRESS and the RevisionIds from
// before the settle and end SUCCEEDED. It blocks instead.
func TestExecuteDoesNotCloseWhenAPackageWithoutProvisionedConcurrencyLeavesOneInProgress(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.lam.SetProvisionedReadyAfter(0)
	e.seedServiceWithPC(2)
	e.lam.SetProvisionedReadyAfter(100000)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: baseConfig()}) // no provisionedConcurrency key
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var be *BlockedError
	var fe *FinalStateError
	if !errors.As(err, &be) || !errors.As(err, &fe) || be.Reason != model.BlockCheckFailed {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if res != nil && res.Status == model.OpSucceeded {
		t.Fatalf("closed SUCCEEDED: %+v", res)
	}
	if st, _ := e.store.GetState(t.Context(), rPK); st.Generation != 1 {
		t.Fatalf("a baseline was written anyway: %+v", st)
	}
}

// A function WITHOUT provisioned concurrency never waits in the close: the observation after the
// steps is read once and nothing sleeps. The wait of the close is only for a PC that is IN_PROGRESS,
// not for every existing function.
func TestExecuteCloseDoesNotWaitForAFunctionWithoutProvisionedConcurrency(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: baseConfig()})
	reads := e.lam.CallCount("GetProvisionedConcurrencyConfig")
	before := len(e.clk.slept())
	observations := 0
	d := e.execDeps()
	inner := d.Observe
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		observations++
		return inner(ctx, aliasName, targets)
	}
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("err = %v result %+v", err, res)
	}
	for _, d := range e.clk.slept()[before:] {
		if d == stableWait {
			t.Fatalf("the close slept %s with no provisioned concurrency anywhere: sleeps = %v", d, e.clk.slept()[before:])
		}
	}
	// EXACT: the run observes twice (the plan and the final observation of the close) and the close
	// does not repeat it. Every observation reads the config once per function, measured here with
	// one direct observation of the same function (the baseline); a repeated observation or a wait in
	// the close adds reads and fails.
	n := e.lam.CallCount("GetProvisionedConcurrencyConfig") - reads
	r0 := e.lam.CallCount("GetProvisionedConcurrencyConfig")
	if _, err := observe.Observe(t.Context(), e.lam, "live", []observe.Target{{Key: "a", Name: e.names["a"]}}); err != nil {
		t.Fatal(err)
	}
	perObservation := e.lam.CallCount("GetProvisionedConcurrencyConfig") - r0
	if perObservation == 0 {
		t.Fatal("an observation does not read the provisioned concurrency: the baseline is meaningless")
	}
	if observations != 2 || n != observations*perObservation {
		t.Fatalf("observations = %d (want 2), reads = %d (want %d): the close observed again with no provisioned concurrency anywhere", observations, n, 2*perObservation)
	}
}

// The lease renewer stays ALIVE during the wait of the close: the wait of a PC that is IN_PROGRESS
// lasts longer than the lease (5 minutes) and only the renewals keep it. The renewer is stopped only
// after the baseline is written, right before Close, so the lease is still held there.
//
// The clock is virtual and shared with the renewer goroutine, so every wait of the close checks that
// the renewer really renewed once a lease-minute of virtual time has passed with no renewal: that is
// what makes the test deterministic (the renewer only needs real time to run, never the other way).
func TestExecuteCloseRenewsTheLeaseWhileItWaitsForTheProvisionedConcurrency(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.lam.SetProvisionedReadyAfter(0)
	e.seedServiceWithPC(2)
	e.lam.SetProvisionedReadyAfter(60) // reads that report IN_PROGRESS after the move: 60 waits of 10 s
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})

	var closeWaits atomic.Int64
	var lastRenewals atomic.Int64
	lastAt := e.clk.Now()
	d := e.execDeps()
	d.Sleep = func(ctx context.Context, dur time.Duration) error {
		if err := e.clk.Sleep(ctx, dur); err != nil {
			return err
		}
		if dur != stableWait { // the renewer sleeps store.RenewEvery; only the wait of the close counts
			return nil
		}
		closeWaits.Add(1)
		if n := e.flaky.updates.Load(); n != lastRenewals.Load() {
			lastRenewals.Store(n)
			lastAt = e.clk.Now()
			return nil
		}
		if e.clk.Now().Sub(lastAt) >= 2*time.Minute { // the renewer must have renewed by now
			deadline := time.Now().Add(2 * time.Second)
			for e.flaky.updates.Load() == lastRenewals.Load() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if e.flaky.updates.Load() == lastRenewals.Load() {
				t.Error("no lease renewal in the wait of the close: the renewer is not alive")
				return context.Canceled
			}
		}
		return nil
	}
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("err = %v result %+v: the lease was not held at Close", err, res)
	}
	if waited := time.Duration(closeWaits.Load()) * stableWait; waited <= store.LeaseDuration {
		t.Fatalf("the close waited %s, not longer than the lease (%s): the scenario proves nothing", waited, store.LeaseDuration)
	}
	if lastRenewals.Load() == 0 {
		t.Fatal("no renewal was seen during the wait of the close")
	}
	if st, err := e.store.GetState(t.Context(), rPK); err != nil || st.Generation != 2 || st.LeaseOwner != "" {
		t.Fatalf("state %+v err %v: want generation 2 and the lease released by the Close", st, err)
	}
}
