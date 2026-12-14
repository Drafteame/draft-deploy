package run

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// A deploy blocked by a failed preflight is resumed once the version is healthy: the turn is taken, the plan
// goes on and the operation closes SUCCEEDED, as an uncut deploy.
func TestResumeFinishesABlockedDeploy(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	s, res, _ := execute(t, e, e.execInput(h, "x1"))
	if res.Status != model.OpBlocked {
		t.Fatalf("setup: %+v", res)
	}
	e.die(s)
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })

	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if err != nil {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	if rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rep.ClosedGeneration != 2 || rep.OperationID != res.OpID {
		t.Fatalf("report = %+v", rep)
	}
	st := e.state(t)
	if st.Availability != model.AvailabilityAvailable || st.Generation != 2 || st.ActiveOperationID != "" || st.LeaseOwner != "" {
		t.Fatalf("state = %+v", st)
	}
	if v := e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("alias on %q", v)
	}
	op := e.op(t, res.OpID)
	if op.Status != model.OpSucceeded || op.BlockReason != "" || op.BlockedStep != 0 {
		t.Fatalf("op = %+v", op)
	}
}

// requestOp creates a closed operation and the request that points at it, as a re-run of the same request id finds
// them (STATE is free: a closed operation does not hold the service).
func (e *env) requestOp(t *testing.T, id, requestID string, op model.Op) {
	t.Helper()
	op.Key = model.Key{PK: rPK, SK: model.OpSK(id)}
	op.Kind, op.Direction, op.Revision = model.OpKindDeploy, model.DirectionForward, 1
	if err := e.store.Do(t.Context(), store.Create(op)); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Do(t.Context(), store.CreateRequestWrite(rPK, store.RequestHash(requestID), id)); err != nil {
		t.Fatal(err)
	}
}

// A FAILED operation is final (contract-12): resume refuses it with the message that tells the way out, writes
// nothing and reports FAILED with the reason and the step.
func TestResumeRefusesAFailedOperation(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.requestOp(t, "op-failed", "req-1", model.Op{Status: model.OpFailed, Phase: model.PhaseDone, BaseGeneration: 1,
		FailReason: model.FailVerifiedNotApplied, FailedStep: 7, PackageRef: e.pkgs.URI(pkgstore.ManifestKey(rService, rStage, h))})
	before := e.state(t)
	in, _ := e.resumeInput(t, h)
	in.RequestID = "req-1"
	rep, err := Resume(t.Context(), e.execDeps(), in)
	var refusal *recover.ResumeRefusalError
	if !errors.Is(err, recover.ErrResumeOfFailedOp) || !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want ErrResumeOfFailedOp", err)
	}
	for _, want := range []string{"FAILED", "VERIFIED_NOT_APPLIED", "step 7", "NEW request id"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the message lacks %q: %v", want, err)
		}
	}
	if rep.Result != "FAILED" || rep.ExitCode != ExitFailed || rep.FailReason != "VERIFIED_NOT_APPLIED" || rep.FailedStep != 7 || rep.OperationID != "op-failed" {
		t.Fatalf("report = %+v", rep)
	}
	if after := e.state(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("the refusal changed STATE: %+v -> %+v", before, after)
	}
	if rows := e.steps(t, "op-failed"); len(rows) != 0 {
		t.Fatalf("the refusal wrote steps: %+v", rows)
	}
}

// CheckResume has no other way to reach a FAILED op (STATE points at an open one): the policy refuses it, and every
// other operation resume must not touch.
func TestResumeRefusalsWithoutAnOpenForwardDeploy(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	ref := e.pkgs.URI(pkgstore.ManifestKey(rService, rStage, h))
	for name, tc := range map[string]struct {
		op   model.Op
		want error
	}{
		"succeeded":   {model.Op{Status: model.OpSucceeded, Phase: model.PhaseDone, PackageRef: ref}, recover.ErrNothingToResume},
		"rolled back": {model.Op{Status: model.OpRolledBack, Phase: model.PhaseDone, PackageRef: ref}, recover.ErrNothingToResume},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
			e.requestOp(t, "op-x", "req-x", tc.op)
			in, _ := e.resumeInput(t, h)
			in.RequestID = "req-x"
			if _, err := Resume(t.Context(), e.execDeps(), in); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	// A free service has nothing to resume.
	in, _ := e.resumeInput(t, h)
	if _, err := Resume(t.Context(), e.execDeps(), in); !errors.Is(err, recover.ErrNothingToResume) {
		t.Fatalf("free service: err = %v", err)
	}
	// A service that was never deployed has no STATE at all.
	fresh := newEnv(t)
	fresh.serverlessFn("a", "code-a")
	in, _ = fresh.resumeInput(t, h)
	if _, err := Resume(t.Context(), fresh.execDeps(), in); !errors.Is(err, recover.ErrNothingToResume) {
		t.Fatalf("no STATE: err = %v", err)
	}
}

// A package that no longer matches its hash is rejected BEFORE the turn is taken: nothing is written, the lease is
// still the old one, and a rollback (which does not need the package) stays possible.
func TestResumeRejectsAPackageThatNoLongerMatchesItsHash(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	s, res, _ := execute(t, e, e.execInput(h, "x1"))
	if res.Status != model.OpBlocked {
		t.Fatalf("setup: %+v", res)
	}
	e.die(s)
	// Someone overwrites the ZIP of the package.
	if _, err := e.s3.PutObject(t.Context(), &s3.PutObjectInput{Bucket: ptr(rBucket), Key: ptr(pkgstore.ZipKey(rService, rStage, h, "a")), Body: strings.NewReader("evil")}); err != nil {
		t.Fatal(err)
	}
	before, steps := e.state(t), len(e.steps(t, res.OpID))

	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	var pe *PackageError
	if !errors.As(err, &pe) || pe.Reason != model.BlockArtifactUnavailable || !errors.Is(err, pkgstore.ErrZipTampered) {
		t.Fatalf("err = %v", err)
	}
	if rep.Result != "FAILED" || rep.ExitCode != ExitFailed {
		t.Fatalf("report = %+v", rep)
	}
	if after := e.state(t); !reflect.DeepEqual(before, after) || len(e.steps(t, res.OpID)) != steps {
		t.Fatalf("a rejected package changed the ledger or STATE: %+v -> %+v", before, after)
	}
}

// The previous run must be confirmed ended: a lease that has not expired, a run GitHub still shows running and a
// GitHub that cannot answer take nothing, and each says "busy" (exit 5).
func TestResumeDoesNotTakeTheTurnWithoutProof(t *testing.T) {
	for name, tc := range map[string]struct {
		prep func(e *env, gh *fakes.GitHub)
		want error
	}{
		"the lease has not expired": {func(e *env, _ *fakes.GitHub) { e.clk.Advance(-store.LeaseDuration) }, recover.ErrLeaseNotExpired},
		"the run is still running": {func(_ *env, gh *fakes.GitHub) {
			gh.SetRun(resumeRepo, 4821, 1, awsapi.RunInProgress)
			gh.SetCancelCompletes(false)
		}, recover.ErrRunStillActive},
		"GitHub does not answer": {func(_ *env, gh *fakes.GitHub) { gh.SetError(errors.New("down")) }, recover.ErrCannotConfirm},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
			e.blockHealth("a", "2")
			s, res, _ := execute(t, e, e.execInput(h, "x1"))
			e.die(s)
			in, gh := e.resumeInput(t, h)
			tc.prep(e, gh)
			in.WaitMax, in.PollEvery = time.Millisecond, time.Millisecond
			before, steps := e.state(t), len(e.steps(t, res.OpID))
			rep, err := Resume(t.Context(), e.execDeps(), in)
			if !errors.Is(err, tc.want) || rep.Result != "BUSY" || rep.ExitCode != ExitBusy {
				t.Fatalf("err = %v, report = %+v", err, rep)
			}
			if name == "the run is still running" && len(gh.Cancels()) != 1 {
				t.Fatalf("takeover must ask GitHub to cancel the run: %v", gh.Cancels())
			}
			if after := e.state(t); !reflect.DeepEqual(before, after) || len(e.steps(t, res.OpID)) != steps {
				t.Fatalf("nothing may be taken: %+v -> %+v", before, after)
			}
		})
	}
}

// After the turn is taken the old process is fenced: it can neither renew nor write, even though it is still running.
func TestResumeFencesTheOldProcess(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	s, _, _ := execute(t, e, e.execInput(h, "x1"))
	old := s.Lease
	e.die(s)
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	in, _ := e.resumeInput(t, h)
	in.Rollout.Interval = 0
	if _, err := Resume(t.Context(), e.execDeps(), in); err != nil {
		t.Fatal(err)
	}
	if err := old.Renew(t.Context()); err == nil {
		t.Fatal("the old process renewed a lease that was taken over")
	}
	if err := old.Transact(t.Context(), store.UpdateRow(model.Key{PK: rPK, SK: model.OpSK(s.r.opID)}, 1, []store.Change{store.Set("phase", model.PhaseRestoring)})); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("a write of the old process was not refused by the fence: %v", err)
	}
}

// ErrResumeRequired is the signal that a deploy found an open operation nobody runs: resume, then, finishes it.
func TestErrResumeRequiredIsAnsweredByResume(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	in := e.execInput(h, "x1")
	in.RequestID = "req-resume"
	s, res, _ := execute(t, e, in)
	e.die(s)

	again := e.execInput(h, "x2")
	again.RequestID = "req-resume"
	rep, err := Deploy(t.Context(), e.execDeps(), again)
	if !errors.Is(err, ErrResumeRequired) || rep.OperationID != res.OpID {
		t.Fatalf("Deploy: %v (%+v)", err, rep)
	}
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	rin, _ := e.resumeInput(t, h)
	rin.RequestID = "req-resume"
	rep, err = Resume(t.Context(), e.execDeps(), rin)
	if err != nil || rep.Result != "SUCCEEDED" || rep.OperationID != res.OpID {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	// The same request id now answers "done", with nothing to resume.
	if _, err := Resume(t.Context(), e.execDeps(), rin); !errors.Is(err, recover.ErrNothingToResume) {
		t.Fatalf("a finished request: %v", err)
	}
}

// A validation is a decision and the repeatable steps run again: none of them is confirmed by reading AWS. The runner has no
// clients, so a read would panic.
func TestValidationAndRepeatableStepsAreSupersededWithoutReadingAWS(t *testing.T) {
	r := &runner{}
	for _, k := range []model.StepKind{model.StepPreflight, model.StepValidateStage, model.StepValidateService,
		model.StepEnsureIAM, model.StepReconcileHTTPAPI, model.StepSyncTriggers} {
		verify, _, err := r.verifierFor(&Session{}, model.Step{Kind: k, Function: "svc-dev-a"})
		if err != nil {
			t.Fatal(err)
		}
		if applied, result, verr := verify(t.Context()); applied || result != "" || verr != nil {
			t.Fatalf("%s: applied=%v result=%q err=%v", k, applied, result, verr)
		}
	}
}

// handEdit changes the published configuration of a function behind draft-deploy's back: a new version with another memory,
// and the alias moved to it (what a console change leaves).
func (e *env) handEdit(t *testing.T, key string) {
	t.Helper()
	name := e.names[key]
	if _, err := e.lam.UpdateFunctionConfiguration(t.Context(), &lambdaUpdate{FunctionName: ptr(name), MemorySize: ptr(int32(256))}); err != nil {
		t.Fatal(err)
	}
	pub, err := e.lam.PublishVersion(t.Context(), &lambdaPublish{FunctionName: ptr(name)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.UpdateAlias(t.Context(), &lambdaAliasUpdate{FunctionName: ptr(name), Name: ptr("live"), FunctionVersion: pub.Version}); err != nil {
		t.Fatal(err)
	}
}

// H1-A: a deploy blocked by DRIFT stopped before it wrote its FUNCTION rows. Resume refuses it (nothing to continue), keeps the DRIFT
// reason for status, writes nothing and does not take the turn.
func TestResumeRefusesAnOperationBlockedByDriftBeforeItsPlan(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	e.handEdit(t, "a")
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	if s, err := Run(t.Context(), e.execDeps(), e.execInput(h, "x1")); err == nil || s != nil {
		t.Fatalf("setup: the deploy must block on drift: %v", err)
	}
	st := e.state(t)
	op := e.op(t, st.ActiveOperationID)
	if op.Status != model.OpBlocked || op.BlockReason != model.BlockDrift {
		t.Fatalf("setup: op = %+v", op)
	}
	e.clk.Advance(store.LeaseDuration + time.Minute)
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if !errors.Is(err, recover.ErrResumeNoPlan) || rep.ExitCode != ExitFailed {
		t.Fatalf("err = %v, report = %+v", err, rep)
	}
	for _, want := range []string{"DRIFT", "NEW request id", "adopt"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the message lacks %q: %v", want, err)
		}
	}
	if after := e.state(t); !reflect.DeepEqual(st, after) {
		t.Fatalf("STATE changed: %+v -> %+v", st, after)
	}
	if after := e.op(t, op.SK[len("OP#"):]); after.BlockReason != model.BlockDrift || after.Status != model.OpBlocked || after.Revision != op.Revision {
		t.Fatalf("the block was overwritten: %+v", after)
	}
}

// H1-B: somebody changes a function the operation had not touched between the block and the resume. Finishing the deploy would
// adopt it without --adopt-drift and without a reason: resume re-checks L3 against the baseline and blocks DRIFT instead. The
// control (TestResumeFinishesABlockedDeploy) shows a resume with no foreign change is not blocked.
func TestResumeBlocksDriftInFunctionsTheOperationDidNotTouch(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b"})
	e.blockHealth("a", "2")
	s, res, _ := execute(t, e, e.execInput(h, "x1"))
	if res.Status != model.OpBlocked {
		t.Fatalf("setup: %+v", res)
	}
	e.die(s)
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	e.handEdit(t, "b")

	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if !errors.Is(err, alias.ErrAliasDrift) || rep.Result != "BLOCKED" || rep.Reason != string(model.BlockDrift) || !strings.Contains(err.Error(), "b.") {
		t.Fatalf("err = %v, report = %+v", err, rep)
	}
	if st := e.state(t); st.Generation != 1 || st.Availability != model.AvailabilityBlocked {
		t.Fatalf("state = %+v", st)
	}
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("a drifted deploy moved the alias to %q", v)
	}
}

// validationPassedResult is the only judge of "validated": a validation closed with a skipped healthcheck is not one.
func TestOnlyAPassedHealthcheckCountsAsValidated(t *testing.T) {
	for result, want := range map[string]bool{`{"healthcheck":"passed"}`: true, `{"healthcheck":"skipped"}`: false, ``: false, `x`: false} {
		if got := validationPassedResult(result); got != want {
			t.Fatalf("%q = %v", result, got)
		}
	}
}

// Another bucket (or key) in OP.packageRef is not the package the operation recorded: rejected before the turn is taken.
func TestResumeRejectsAPackageRefThatIsNotTheVerifiedPackage(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	s, res, _ := execute(t, e, e.execInput(h, "x1"))
	e.die(s)
	op := e.op(t, res.OpID)
	other := "s3://other-bucket/" + pkgstore.ManifestKey(rService, rStage, h)
	if err := e.store.Do(t.Context(), store.UpdateRow(op.Key, op.Revision, []store.Change{store.Set("packageRef", other)})); err != nil {
		t.Fatal(err)
	}
	before := e.state(t)
	in, _ := e.resumeInput(t, h)
	var pe *PackageError
	if _, err := Resume(t.Context(), e.execDeps(), in); !errors.As(err, &pe) || !errors.Is(err, pkgstore.ErrManifestTampered) {
		t.Fatalf("err = %v", err)
	}
	if after := e.state(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("STATE changed: %+v -> %+v", before, after)
	}
}

// A change outside the version (a tag) of a function the operation never touched is drift too.
func TestResumeBlocksOutOfVersionDriftInUntouchedFunctions(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b"})
	e.blockHealth("a", "2")
	s, _, _ := execute(t, e, e.execInput(h, "x1"))
	e.die(s)
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	if _, err := e.lam.TagResource(t.Context(), &lambda.TagResourceInput{Resource: ptr(e.chuFunctionARN(t, "b")), Tags: map[string]string{"team": "other"}}); err != nil {
		t.Fatal(err)
	}
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if !errors.Is(err, alias.ErrAliasDrift) || rep.Reason != string(model.BlockDrift) || !strings.Contains(err.Error(), "b.tags.team") {
		t.Fatalf("err = %v, report = %+v", err, rep)
	}
}

// Reserved and provisioned concurrency are not drift (autoscaling changes them): a resume does not block on them.
func TestResumeDoesNotBlockOnConcurrencyDifferences(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b"})
	e.blockHealth("a", "2")
	s, _, _ := execute(t, e, e.execInput(h, "x1"))
	e.die(s)
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	if _, err := e.lam.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: ptr(e.names["b"]), ReservedConcurrentExecutions: ptr(int32(7))}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: ptr(e.names["b"]), Qualifier: ptr("live"), ProvisionedConcurrentExecutions: ptr(int32(3))}); err != nil {
		t.Fatal(err)
	}
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if err != nil || rep.Reason == string(model.BlockDrift) {
		t.Fatalf("err = %v, report = %+v, want no drift block", err, rep)
	}
}
