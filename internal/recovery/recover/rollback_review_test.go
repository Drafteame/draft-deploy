package recover

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// --- 2. closing a pending step: guard first, span and event as the engine -------------

func TestResolvePendingRunsTheLeaseGuardBeforeReadingAWS(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	seq := f.step(model.StepUpdateCode, model.StepIntent, map[string]any{"codeSha256": f.latestSHA("a")})
	f.expire(awsapi.RunCompleted) // the lease the old process holds is expired as far as it knows
	r := &rollbacker{d: f.deps(), in: f.input("exec-2"), pk: rbPK, lease: f.old, work: t.Context(), state: f.state(), keys: map[string]string{}}
	eng, err := engine.New(r.work, engine.Config{PK: rbPK, OpID: rbOp, ExecutionID: "exec-2", Lease: f.old, Steps: f.st, Clock: f.clk})
	if err != nil {
		t.Fatal(err)
	}
	r.kit = &rollbackKit{eng: eng}
	r.view = readLedger(f.steps())
	reads := f.lam.CallCount("GetFunction")
	if err := r.resolvePending(); err == nil {
		t.Fatal("resolvePending closed a step with the lease gone")
	}
	if f.lam.CallCount("GetFunction") != reads {
		t.Fatal("AWS was read with the lease gone (rule 5)")
	}
	if got := f.stepStatus(seq); got != model.StepIntent {
		t.Fatalf("step is %s, want it left INTENT", got)
	}
}

func TestClosePendingEmitsTheVerifySpanAndEvent(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	f, _ := pendingDeploy(t, model.StepUnknown, true)
	if _, err := Rollback(ctx, f.deps(), f.input("exec-2")); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, v := range rec.Named(telemetry.SpanStepVerify) {
		if len(v.EventsNamed(telemetry.EventVerifyAlreadyDone)) == 1 {
			found = true
			parent := rec.Named(telemetry.SpanStep)
			var ok bool
			for _, p := range parent {
				if p.SpanID == v.ParentID {
					ok = true
				}
			}
			if !ok {
				t.Fatalf("verify span is not a child of a recovery.step:\n%s", rec.Tree())
			}
		}
	}
	if !found {
		t.Fatalf("no recovery.step.verify with verify.already_applied for the pending step:\n%s", rec.Tree())
	}
	telemetrytest.AssertNoValue(t, rec, rbSecret)
}

// --- 3. everything is read again after the lease --------------------------------------

type rbInjectGitHub struct {
	awsapi.GitHub
	onStatus func()
}

func (g *rbInjectGitHub) RunAttemptStatus(ctx context.Context, repo string, id int64, att int) (awsapi.RunStatus, error) {
	if g.onStatus != nil {
		g.onStatus()
		g.onStatus = nil
	}
	return g.GitHub.RunAttemptStatus(ctx, repo, id, att)
}

func TestRollbackReadsTheLedgerAgainAfterTheLease(t *testing.T) {
	f := newRBFxWith(t, nil, "a", "d")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "d": model.ClassDelete})
	f.block()
	d := f.deps()
	d.GitHub = &rbInjectGitHub{GitHub: f.gh, onStatus: func() {
		// Between prepare and the lease the previous process confirmed an irreversible delete.
		if _, err := f.lam.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(rbName("d"))}); err != nil {
			t.Error(err)
		}
		f.seq++
		row := model.Step{Key: model.Key{PK: rbPK, SK: model.StepSK(rbOp, f.seq)}, Kind: model.StepDeleteFunction, Status: model.StepConfirmed, Function: rbName("d"),
			Desired: rbDesired(map[string]any{"alias": "live", "function": rbName("d"), "mode": "after_validation"}), LeaseEpoch: 1}
		if err := f.st.Do(t.Context(), store.Create(row)); err != nil {
			t.Error(err)
		}
	}}
	_, err := Rollback(t.Context(), d, f.input("exec-2"))
	if !errors.Is(err, ErrRollbackIrreversible) {
		t.Fatalf("err = %v, want the irreversible refusal from the ledger read under the lease", err)
	}
}

// --- 4. an orphan the baseline lists with Exists=false ---------------------------------

func TestRollbackOrphanCheckHoldsForAFunctionTheBaselineListedAsAbsent(t *testing.T) {
	f := newRBFxWith(t, func(f *rbFx) {
		if _, err := f.lam.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(rbName("x"))}); err != nil {
			t.Fatal(err)
		}
	}, "a", "x") // the baseline has x with Exists=false
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "x": model.ClassCreate})
	f.createFn("x") // exists now, but its create was never confirmed
	f.step(model.StepCreateFunction, model.StepFailed, map[string]any{"function": rbName("x"), "runtime": "provided.al2023"})
	f.block()
	_, err := f.rollback("exec-2")
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockManualIntervention || !strings.Contains(err.Error(), "still exists") {
		t.Fatalf("err = %v, want the orphan to block even though the baseline names it", err)
	}
	if !f.exists("x") {
		t.Fatal("the orphan was deleted without proof")
	}
}

// --- 6. cut between Baseline.Put and Close ---------------------------------------------

// dyingBaseline dies (Goexit) right after the first successful Put of a generation.
type dyingBaseline struct {
	baseline.Baseline
	dieAfterPut bool
	puts        int
}

func (d *dyingBaseline) Put(ctx context.Context, service, stage string, gen int64, snap model.Snapshot) (baseline.Ref, error) {
	ref, err := d.Baseline.Put(ctx, service, stage, gen, snap)
	d.puts++
	if err == nil && d.dieAfterPut {
		d.dieAfterPut = false
		runtime.Goexit()
	}
	return ref, err
}

// The process dies after the baseline of generation+1 is in S3 and before the close: the next
// one writes the same baseline again (idempotent by content) and closes. The test never builds
// the baseline key: it reads through the store's own reference (STATE.baselineRef/sha).
func TestRollbackCutBetweenTheBaselinePutAndTheCloseIsFinished(t *testing.T) {
	f := blockedDeploy(t)
	db := &dyingBaseline{Baseline: f.bl, dieAfterPut: true}
	d := f.deps()
	d.Baseline = db
	done := make(chan struct{})
	finished := false
	go func() {
		defer close(done)
		_, _ = Rollback(t.Context(), d, f.input("exec-2"))
		finished = true
	}()
	<-done
	if finished {
		t.Fatal("the process was meant to die after the Put")
	}
	if s := f.state(); s.Generation != 1 || s.Availability == model.AvailabilityAvailable {
		t.Fatalf("STATE = %+v: the close must not have happened", s)
	}
	d.Baseline = db
	in := RollbackInput{Service: "svc", Stage: "dev", Account: "123456789012", Region: "us-east-1", Repo: rbRepo, Owner: f.nextTurn(4900, 4901)}
	res, err := Rollback(t.Context(), d, in)
	if err != nil {
		t.Fatalf("second process: %v", err)
	}
	f.requireClosed(t, res)
	if db.puts != 2 {
		t.Fatalf("puts = %d, want 2 (the first one before the cut, the same content again after it)", db.puts)
	}
}

// --- 7. checkFinal, the verifier guard, a third version ---------------------------------

// rbAfterMove runs a hook after an UpdateAlias of the rollback went through.
type rbAfterMove struct {
	*rbHookLambda
	after func()
}

func (h *rbAfterMove) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	out, err := h.Lambda.UpdateAlias(ctx, in, o...)
	if err == nil && h.after != nil {
		h.after()
		h.after = nil
	}
	return out, err
}

func TestRollbackFinalCheckRefusesAnAliasThatDoesNotServeOnlyThePreviousVersion(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	if _, err := f.lam.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(rbName("a")), ZipFile: []byte("third")}); err != nil {
		t.Fatal(err)
	}
	third, err := f.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(rbName("a"))})
	if err != nil {
		t.Fatal(err)
	}
	f.block()
	d := f.deps()
	d.Clients.Lambda = &rbAfterMove{rbHookLambda: &rbHookLambda{Lambda: f.lam}, after: func() {
		// Right after the restore, someone sends the alias to a third version.
		if _, err := f.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(rbName("a")), Name: aws.String("live"), FunctionVersion: third.Version}); err != nil {
			t.Error(err)
		}
	}}
	_, err = Rollback(t.Context(), d, f.input("exec-2"))
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockManualIntervention || !strings.Contains(err.Error(), "does not serve only") {
		t.Fatalf("err = %v, want the final check to refuse", err)
	}
	if s := f.state(); s.Generation != 1 {
		t.Fatalf("STATE = %+v: nothing may close over an alias nobody expects", s)
	}
}

// The second photo of a verify is taken after a wait and behind the lease guard: if the lease
// is gone by then the read must not happen and the step stays pending.
func TestRollbackPendingVerifyIsGuardedBetweenItsPhotos(t *testing.T) {
	f, seq := pendingDeploy(t, model.StepIntent, false) // not applied: the verify takes a second photo
	d := f.deps()
	d.Sleep = func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() } // no renewals
	d.Clock = &rbWaitClock{rbClock: f.clk}                                                        // the settle wait takes 6 minutes
	_, err := Rollback(t.Context(), d, f.input("exec-2"))
	if err == nil {
		t.Fatal("rollback went on after its lease ran out during the settle wait")
	}
	if got := f.stepStatus(seq); got != model.StepIntent {
		t.Fatalf("step is %s: a verify that lost the lease must not close it", got)
	}
}

type rbWaitClock struct{ *rbClock }

func (c *rbWaitClock) Sleep(ctx context.Context, d time.Duration) error {
	return c.rbClock.Sleep(ctx, d+6*time.Minute)
}

func TestRollbackRefusesAnAliasThatAlsoRoutesToAThirdVersion(t *testing.T) {
	f := blockedDeploy(t)
	if _, err := f.lam.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(rbName("a")), ZipFile: []byte("third")}); err != nil {
		t.Fatal(err)
	}
	third, err := f.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(rbName("a"))})
	if err != nil {
		t.Fatal(err)
	}
	// The alias serves the deploy's version 2 and sends 10% to a third one.
	if _, err := f.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(rbName("a")), Name: aws.String("live"), FunctionVersion: aws.String("2"),
		RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{aws.ToString(third.Version): 0.1}}}); err != nil {
		t.Fatal(err)
	}
	_, err = f.rollback("exec-2")
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockManualIntervention || !strings.Contains(err.Error(), "also routes traffic") {
		t.Fatalf("err = %v, want a block naming the third version", err)
	}
	if v := f.aliasVersion("a"); v != "2" {
		t.Fatalf("alias a = %s: it must not be restored blind", v)
	}
}
