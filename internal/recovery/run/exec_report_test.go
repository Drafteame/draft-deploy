package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/iam"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// The whole deploy under a recorder: run > steps, prune, close; the outcome and the
// generation on the run span; no env value anywhere; every span ended (the recorder
// fails the test otherwise); the report carries the trace id of that run.
func TestDeploySpansReportAndNoValues(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	rep, err := Deploy(ctx, e.execDeps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, string(telemetry.AttrDeployOutcome), "closed")
	run.RequireAttr(t, string(telemetry.AttrDeployGenerationDone), int64(2))
	if rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rep.ClosedGeneration != 2 || rep.TraceID != run.TraceID {
		t.Fatalf("report = %+v (run trace %s)", rep, run.TraceID)
	}
	children := map[string]int{}
	for _, c := range rec.Children(run) {
		children[c.Name]++
	}
	for _, want := range []telemetry.SpanName{telemetry.SpanStep, telemetry.SpanPrune, telemetry.SpanClose} {
		if children[want.String()] == 0 {
			t.Errorf("recovery.run has no %s child: %v", want, children)
		}
	}
	rec.One(t, telemetry.SpanClose).RequireAttr(t, string(telemetry.AttrDBTransactionItems), int64(2)) // STATE (fenced) and OP
	telemetrytest.AssertNoValue(t, rec, rSecret, "exec-x1")
}

// A block ends the run span in error, with the reason and the step, and emits the
// `blocked` event; the run ends once.
func TestDeployBlockedSpanReasonStepAndEvent(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.failHealth("a", "2")
	rep, err := Deploy(ctx, e.execDeps(), e.execInput(h, "x1"))
	var be *BlockedError
	if !errors.As(err, &be) {
		t.Fatalf("err = %v", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, string(telemetry.AttrDeployOutcome), "blocked")
	run.RequireAttr(t, string(telemetry.AttrDeployBlockReason), "CHECK_FAILED")
	if got := run.String(string(telemetry.AttrDeployBlockStep)); !strings.HasPrefix(got, be.OpID+"#STEP#") {
		t.Fatalf("deploy.block.step = %q", got)
	}
	if len(run.EventsNamed(telemetry.EventBlocked)) != 1 {
		t.Fatalf("blocked events = %d", len(run.EventsNamed(telemetry.EventBlocked)))
	}
	run.RequireError(t, telemetry.ClassifyError(err))
	if rep.Result != "BLOCKED" || rep.Reason != "CHECK_FAILED" || rep.ExitCode != ExitBlocked || rep.OperationID != be.OpID {
		t.Fatalf("report = %+v", rep)
	}
	telemetrytest.AssertNoValue(t, rec, rSecret)
}

// db.own_write implies db.condition_failed on the close (DBInfo rule): a close
// whose answer was lost is recognised as ours on the retry and the generation
// moves once.
func TestDeployCloseOwnWriteImpliesConditionFailed(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := e.finalObserve(func(*model.Snapshot) { e.flaky.loseTransactAnswers(1) })(e.execDeps())
	rep, err := Deploy(ctx, d, e.execInput(h, "x1"))
	if err != nil || rep.ClosedGeneration != 2 {
		t.Fatalf("report %+v err %v", rep, err)
	}
	closes := rec.Named(telemetry.SpanClose)
	if len(closes) != 2 {
		t.Fatalf("close spans = %d, want the lost attempt and the retry", len(closes))
	}
	c := closes[len(closes)-1]
	c.RequireAttr(t, string(telemetry.AttrDBOwnWrite), true)
	c.RequireAttr(t, string(telemetry.AttrDBConditionFailed), true)
	if st, _ := e.store.GetState(t.Context(), rPK); st.Generation != 2 {
		t.Fatalf("generation = %d", st.Generation)
	}
}

// A request that already finished is answered from its OP; the session ends its
// run span (the recorder checks that no span is left open) and nothing is
// executed.
func TestDeployDoneSessionFinishesItsRunSpan(t *testing.T) {
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"
	if _, err := Deploy(ctx, e.execDeps(), in); err != nil {
		t.Fatal(err)
	}
	before := e.mutations()
	rep, err := Deploy(ctx, e.execDeps(), in)
	if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK {
		t.Fatalf("report %+v err %v", rep, err)
	}
	if e.mutations() != before {
		t.Fatal("a finished request changed AWS again")
	}
	if n := len(rec.Named(telemetry.SpanRun)); n != 2 {
		t.Fatalf("run spans = %d, want 2 (both ended)", n)
	}
}

// Exit code per Op.Status.
func TestExitCodeOfStatus(t *testing.T) {
	for status, want := range map[model.OpStatus]int{
		model.OpSucceeded: ExitOK, model.OpBlocked: ExitBlocked, model.OpRolledBack: ExitNotDeployed,
		model.OpAdopted: ExitNotDeployed, model.OpCancelled: ExitNotDeployed,
		model.OpFailed: ExitFailed, model.OpPending: ExitInProgress, model.OpRunning: ExitInProgress, model.OpRollingBack: ExitInProgress,
	} {
		if got := ExitCodeOf(status); got != want {
			t.Errorf("ExitCodeOf(%s) = %d, want %d", status, got, want)
		}
	}
}

// The report of every way a run can end.
func TestReportOfError(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		res    *Result
		result string
		reason string
		op     string
		exit   int
	}{
		"closed":          {nil, &Result{OpID: "op-1", ClosedGeneration: 3}, "SUCCEEDED", "", "op-1", ExitOK},
		"blocked":         {&BlockedError{OpID: "op-2", Reason: model.BlockDrift, Cause: errors.New("x")}, &Result{OpID: "op-2"}, "BLOCKED", "DRIFT", "op-2", ExitBlocked},
		"lease gone":      {errors.New("no block"), &Result{OpID: "op-3", BlockReason: model.BlockLeaseLost}, "IN_PROGRESS", "LEASE_LOST", "op-3", ExitInProgress},
		"busy":            {&BusyError{OpID: "op-4"}, nil, "BUSY", "", "op-4", ExitBusy},
		"service blocked": {&ServiceBlockedError{OpID: "op-5"}, nil, "BLOCKED", "", "op-5", ExitBlocked},
		"bad package":     {&PackageError{Reason: model.BlockArtifactUnavailable, Cause: errors.New("x")}, nil, "FAILED", "ARTIFACT_UNAVAILABLE", "", ExitFailed},
		"anything else":   {errors.New("boom"), nil, "FAILED", "", "", ExitFailed},
	} {
		t.Run(name, func(t *testing.T) {
			rep := reportOfError(tc.err, tc.res, "tid")
			if rep.Result != tc.result || rep.Reason != tc.reason || rep.OperationID != tc.op || rep.ExitCode != tc.exit || rep.TraceID != "tid" {
				t.Fatalf("report = %+v", rep)
			}
		})
	}
}

// The result file: schemaVersion 1, the fields C3 reads and the trace id, atomic
// (no temporary file left), private, written for a blocked deploy too, and without
// anything that is not in the Report.
func TestWriteResultFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "result.json")
	rep := reportOfError(&BlockedError{OpID: "op-9", Reason: model.BlockAWSResultUnknown, Cause: errors.New("secret-cause")}, &Result{OpID: "op-9", Warnings: []string{"w"}}, "0af7651916cd43dd8448eb211c80319c")
	if err := WriteResultFile(path, rep); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{
		"schemaVersion": float64(1), "result": "BLOCKED", "reason": "AWS_RESULT_UNKNOWN", "operationId": "op-9", "traceId": "0af7651916cd43dd8448eb211c80319c",
	} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
	if strings.Contains(string(raw), "secret-cause") || strings.Contains(string(raw), "ExitCode") {
		t.Fatalf("the file leaks the cause or the exit code: %s", raw)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", fi.Mode())
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
	if err := WriteResultFile("", rep); err != nil {
		t.Fatalf("an empty path must write nothing: %v", err)
	}
	if err := WriteResultFile(filepath.Join(dir, "missing", "r.json"), rep); err == nil {
		t.Fatal("writing into a missing directory must fail")
	}
}

// What failed, to the closed code of OP.blockReason. Each row is a rule of the
// mapping; the lease and the unknown result come before everything else.
func TestBlockReasonOf(t *testing.T) {
	stepFailed := func(err error) error { return &engine.StepFailedError{Seq: 3, Err: err} }
	for name, tc := range map[string]struct {
		err  error
		want model.BlockReason
	}{
		"lease lost":            {fmt.Errorf("x: %w", store.ErrLeaseLost), model.BlockLeaseLost},
		"lease too short":       {store.ErrLeaseTooShort, model.BlockLeaseLost},
		"renewal failed":        {fmt.Errorf("%w: 30s left", ErrRenewalFailed), model.BlockLeaseLost},
		"lease beats unknown":   {errors.Join(store.ErrLeaseLost, engine.ErrResultUnknown), model.BlockLeaseLost},
		"unknown step":          {&engine.UnknownError{Seq: 2}, model.BlockAWSResultUnknown},
		"alias drift":           {stepFailed(alias.ErrAliasDrift), model.BlockDrift},
		"iam removal":           {stepFailed(iam.ErrRemovalRejected), model.BlockUnsupportedChange},
		"unsupported plan":      {&UnsupportedPlanError{Reason: "x"}, model.BlockUnsupportedChange},
		"code storage":          {stepFailed(&types.CodeStorageExceededException{}), model.BlockCodeStorageQuota},
		"healthcheck":           {stepFailed(&alias.HealthcheckError{}), model.BlockCheckFailed},
		"validation":            {stepFailed(&alias.ValidationError{}), model.BlockCheckFailed},
		"baseline unavailable":  {alias.ErrBaselineUnavailable, model.BlockCheckFailed},
		"delete gate":           {lifecycle.ErrValidationPending, model.BlockCheckFailed},
		"not comparable":        {&IncompleteBaselineError{Function: "a"}, model.BlockCheckFailed},
		"throttling ran out":    {stepFailed(&types.TooManyRequestsException{}), model.BlockAWSError},
		"anything AWS answered": {stepFailed(errors.New("InternalFailure")), model.BlockAWSError},
		"canceled from outside": {context.Canceled, model.BlockManualIntervention},
	} {
		t.Run(name, func(t *testing.T) {
			if got := blockReasonOf(tc.err); got != tc.want {
				t.Fatalf("blockReasonOf = %s, want %s", got, tc.want)
			}
		})
	}
}

// Stale triggers are removed only behind a passed healthcheck; without one the
// removal is skipped and reported, and the sync before it is untouched.
func TestRemoveStaleIsSkippedWithoutAPassedValidation(t *testing.T) {
	x := &executor{kit: &Kit{}, ctx: context.Background()}
	if err := x.syncTriggers(PlanStep{Kind: model.StepSyncTriggers, Function: "a", Spec: StepSpec{RemoveStale: true}}); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(x.warnings) != 1 || !strings.Contains(x.warnings[0], "not removed") || !strings.Contains(x.warnings[0], Workaround) {
		t.Fatalf("warnings = %v", x.warnings)
	}
	x.validatedPassed = true
	err := x.syncTriggers(PlanStep{Kind: model.StepSyncTriggers, Function: "a", Spec: StepSpec{RemoveStale: true}})
	var mc *MissingClientError
	if !errors.As(err, &mc) {
		t.Fatalf("with a passed validation the removal must go to the Kit (and find it unwired here): %v", err)
	}
}

// Every error of this package lands in a class of the closed enum, and the ones that
// mean "someone else holds this" or "this plan cannot run" are not "unknown".
func TestErrorClassesOfTheExecutionAreInTheClosedEnum(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"resume required":  {fmt.Errorf("%w (operation x)", ErrResumeRequired), telemetry.ClassConflict},
		"not deployed":     {&NotDeployedError{OpID: "op", Status: model.OpRolledBack}, telemetry.ClassConflict},
		"unsupported plan": {&UnsupportedPlanError{Reason: "x"}, telemetry.ClassValidation},
		"alias mismatch":   {ErrAliasMismatch, telemetry.ClassValidation},
		"not comparable":   {&IncompleteBaselineError{Function: "a"}, telemetry.ClassValidation},
		"blocked":          {&BlockedError{OpID: "op", Reason: model.BlockDrift, Cause: ErrAliasMismatch}, telemetry.ClassValidation},
	} {
		t.Run(name, func(t *testing.T) {
			got := telemetry.ClassifyError(tc.err)
			if !telemetry.IsClass(got) || got != tc.want {
				t.Fatalf("class = %q, want %q", got, tc.want)
			}
		})
	}
}

// No environment value reaches the ledger, the baseline document in S3, a span or
// an error, in a deploy that changes the environment and in one that is blocked.
func TestExecuteNeverWritesEnvValuesAnywhere(t *testing.T) {
	for name, blocked := range map[string]bool{"closed": false, "blocked": true} {
		t.Run(name, func(t *testing.T) {
			rec, ctx := telemetrytest.NewRecorder(t)
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			cfg := baseConfig()
			cfg["environment"] = set(map[string]string{"API_KEY": rSecret + "-new"})
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
			if blocked {
				e.failHealth("a", "2")
			}
			d := e.execDeps()
			d.ResolveEnv = func(context.Context, map[string]string) error { return nil }
			rep, err := Deploy(ctx, d, e.execInput(h, "x1"))
			if blocked == (err == nil) {
				t.Fatalf("err = %v", err)
			}
			if err != nil && strings.Contains(err.Error(), rSecret) {
				t.Fatalf("the error leaks a value: %v", err)
			}
			rows := e.steps(t, rep.OperationID)
			if !slices.Contains(stepKinds(rows), model.StepUpdatePublishedConfig) {
				t.Fatalf("the deploy never sent the environment (steps %v): the check would pass vacuously", stepKinds(rows))
			}
			for _, r := range rows {
				if strings.Contains(r.Desired, rSecret) || strings.Contains(r.Result, rSecret) {
					t.Fatalf("step %s carries a value: %+v", r.SK, r)
				}
			}
			if !blocked {
				out, err := e.s3.GetObject(t.Context(), &s3.GetObjectInput{Bucket: ptr(rBucket), Key: ptr(baseline.Key(rService, rStage, 2, e.state(t).BaselineSHA256))})
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := io.ReadAll(out.Body)
				if strings.Contains(string(raw), rSecret) {
					t.Fatal("the baseline document carries a value")
				}
			}
			if strings.Contains(fmt.Sprint(rep), rSecret) {
				t.Fatal("the report carries a value")
			}
			telemetrytest.AssertNoValue(t, rec, rSecret)
		})
	}
}

// A package prepared against an older generation stops with StalePackageError (exit 1,
// nothing changed) and the same package deploys with --reauthorize (who and why).
func TestDeployStalePackageNeedsReauthorize(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.onboard() // generation 1
	h := e.uploadPkg(i64(0), pkgFn{key: "a", code: "code-a2"})
	rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	var stale *planner.StalePackageError
	if !errors.As(err, &stale) || rep.ExitCode != ExitFailed || rep.Result != "FAILED" {
		t.Fatalf("rep %+v err %v", rep, err)
	}
	in := e.execInput(h, "x2")
	in.Reauthorize = &Reauthorization{Actor: "octocat", Reason: "hotfix"}
	rep, err = Deploy(t.Context(), e.execDeps(), in)
	if err != nil || rep.Result == "FAILED" {
		t.Fatalf("with the flag: rep %+v err %v", rep, err)
	}
}

// A re-run of a request whose operation ended ROLLED_BACK, ADOPTED or CANCELLED is never a
// success: Deploy itself (not only ExitCodeOf) exits 3 with an error that says to use a NEW
// request id, creates no operation and takes no lease; the run span is not "closed".
func TestDeployOfARequestThatWasNotDeployedExitsThreeAndCreatesNothing(t *testing.T) {
	for status, outcome := range map[model.OpStatus]string{
		model.OpRolledBack: "rolled_back", model.OpAdopted: "canceled", model.OpCancelled: "canceled",
	} {
		t.Run(string(status), func(t *testing.T) {
			rec, ctx := telemetrytest.NewRecorder(t)
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
			pk := rPK
			hash := store.RequestHash("req-x")
			op := model.Op{Key: model.Key{PK: pk, SK: model.OpSK("op-old")}, Kind: model.OpKindDeploy, Status: status, Phase: model.PhaseDone,
				Direction: model.DirectionForward, Revision: 1, PackageRef: e.pkgs.URI(pkgstore.ManifestKey(rService, rStage, h))}
			if err := e.store.Transact(t.Context(), store.Create(op), store.CreateRequestWrite(pk, hash, "op-old")); err != nil {
				t.Fatal(err)
			}
			rows, mut := e.ddb.Len(), e.mutations()
			in := e.execInput(h, "x1")
			in.RequestID = "req-x"
			rep, err := Deploy(ctx, e.execDeps(), in)
			var nd *NotDeployedError
			if !errors.As(err, &nd) || rep.ExitCode != ExitNotDeployed || rep.OperationID != "op-old" {
				t.Fatalf("report %+v err %v", rep, err)
			}
			if !strings.Contains(err.Error(), "NEW --request-id") {
				t.Fatalf("the message does not say how to retry: %v", err)
			}
			if e.ddb.Len() != rows || e.mutations() != mut {
				t.Fatalf("the re-run created or changed something: rows %d -> %d", rows, e.ddb.Len())
			}
			rec.One(t, telemetry.SpanRun).RequireAttr(t, string(telemetry.AttrDeployOutcome), outcome)
		})
	}
}
