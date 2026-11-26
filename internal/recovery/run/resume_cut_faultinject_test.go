//go:build faultinject

package run

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"

	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// cutPanic is how a test kills the process: a panic that nothing but the test recovers. Nothing after it
// runs (no block is written, no restore is tried), exactly as for a process that is killed.
type cutPanic struct{ step, phase string }

// cutScenario is a service with every kind of step the plan has before the validation: a code change, a code
// and configuration change, a new function and a field outside the version.
func cutScenario(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	cfgA := baseConfig()
	cfgA["concurrency"] = set(5)
	cfgB := baseConfig()
	cfgB["memorySize"] = set(256)
	h := e.uploadPkg(i64(1),
		pkgFn{key: "a", code: "code-a2", config: cfgA},
		pkgFn{key: "b", code: "code-b2", config: cfgB},
		pkgFn{key: "c", code: "code-c"},
	)
	return e, h
}

// outcome is what an uncut deploy leaves, without the opaque RevisionIds (a repeated call may bump them).
type outcome struct {
	Functions  map[string]fnOutcome
	Generation int64
	Status     model.OpStatus
	Baseline   map[string]fnOutcome
}

type fnOutcome struct {
	Routing   map[string]float64
	Versions  []string
	Code      string
	Published model.PublishedConfig
	Reserved  int32
}

func fnOf(fs model.FunctionSnapshot) fnOutcome {
	o := fnOutcome{Routing: fs.AliasRouting, Versions: slices.Clone(fs.Versions), Code: fs.PublishedCodeSHA256, Published: fs.Published}
	o.Published.RevisionID = ""
	if fs.ReservedConcurrency != nil {
		o.Reserved = *fs.ReservedConcurrency
	}
	return o
}

func (e *env) outcome(t *testing.T, opID string) outcome {
	t.Helper()
	targets := append(e.targets(), observe.Target{Key: "c", Name: rService + "-" + rStage + "-c"})
	snap, err := observe.Observe(t.Context(), e.lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	st := e.state(t)
	out := outcome{Functions: map[string]fnOutcome{}, Baseline: map[string]fnOutcome{}, Generation: st.Generation, Status: e.op(t, opID).Status}
	for k, fs := range snap.Functions {
		out.Functions[k] = fnOf(fs)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, refOf(st))
	if err != nil {
		t.Fatal(err)
	}
	for k, fs := range doc.Snapshot.Functions {
		out.Baseline[k] = fnOf(fs)
	}
	return out
}

// shaDeps is execDeps whose observation reports the real code hash of a version made from S3 (as AWS does), so a function whose alias
// already serves the new code reads as the new code: without it every function would always read as "changed" and the plan
// could not tell the state before the deploy from the state now.
func (e *env) shaDeps() Deps {
	d := e.execDeps()
	lam := d.Clients.Lambda
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		snap, err := observe.Observe(ctx, lam, aliasName, targets)
		for k, fs := range snap.Functions {
			if fs.Exists {
				fs.Latest = fs.Published
				fs.Latest.EphemeralStorageMB, fs.Latest.Tracing = 512, "PassThrough"
				if len(fs.Latest.Architectures) == 0 {
					fs.Latest.Architectures = []string{"arm64"}
				}
				snap.Functions[k] = fs
			}
		}
		return snap, err
	}
	return d
}

// runUntilCut runs the deploy until the hook kills it. It reports the session and whether it was killed.
func runUntilCut(t *testing.T, e *env, in Input) (s *Session, died bool) {
	t.Helper()
	var err error
	s, err = Run(t.Context(), e.shaDeps(), in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(cutPanic); !ok {
				panic(r)
			}
			died = true
		}
	}()
	_, _ = s.Execute()
	return s, false
}

// Cut after every step of the plan (at each of the four points of a step) and resume from another process:
// the operation ends as the same deploy with no cut, with the same AWS, the same generation and the same
// baseline, and nothing is left pending.
func TestResumeAfterACutAtEveryStepEndsLikeAnUncutDeploy(t *testing.T) {
	cutEveryStep(t, cutScenario, 3, 15)
}

// directScenario: a function with provisioned concurrency flips directly (no stages), and another is a plain gradual rollout.
func directScenario(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	cfgA := baseConfig()
	cfgA["provisionedConcurrency"] = set(1)
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfgA}, pkgFn{key: "b", code: "code-b2"})
}

// The same cut at every step for a direct flip with provisioned concurrency.
func TestResumeAfterACutAtEveryStepOfADirectFlipWithProvisionedConcurrency(t *testing.T) {
	cutEveryStep(t, directScenario, 2, 10)
}

func cutEveryStep(t *testing.T, scenario func(*testing.T) (*env, string), validations, minSteps int) {
	t.Helper()
	ref, h := scenario(t)
	_, res, err := executeSha(t, ref, ref.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("uncut deploy: %v", err)
	}
	want := ref.outcome(t, res.OpID)
	total := len(ref.steps(t, res.OpID))
	if total < minSteps {
		t.Fatalf("the scenario has %d steps: too few to cover the plan", total)
	}
	for n := 1; n <= total; n++ {
		for _, ph := range fault.Phases {
			t.Run(fmt.Sprintf("step%02d_%s", n, ph), func(t *testing.T) {
				e, h := scenario(t)
				hook, err := faults.NewCutHook(fmt.Sprintf("%d:%s", n, ph), func(step string, p fault.Phase) error { panic(cutPanic{step, string(p)}) })
				if err != nil {
					t.Fatal(err)
				}
				restore := faults.Install(hook)
				t.Cleanup(restore)
				s, died := runUntilCut(t, e, e.execInput(h, "x1"))
				restore()
				if !died {
					t.Fatalf("the cut at %d:%s never happened", n, ph)
				}
				opID := s.r.opID
				e.die(s)

				in, _ := e.resumeInput(t, h)
				rep, err := Resume(t.Context(), e.shaDeps(), in)
				if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rep.OperationID != opID {
					t.Fatalf("Resume: %v (%+v)", err, rep)
				}
				if got := e.outcome(t, opID); !reflect.DeepEqual(got, want) {
					t.Fatalf("after the cut and the resume\n got %+v\nwant %+v", got, want)
				}
				rows := e.steps(t, opID)
				for _, row := range rows {
					if row.Status == model.StepIntent || row.Status == model.StepUnknown {
						t.Fatalf("step %s (%s) is still %s", row.SK, row.Kind, row.Status)
					}
				}
				// The step the cut left pending was closed by what AWS says: applied is CONFIRMED, not applied is FAILED, and
				// a validation (PREFLIGHT, VALIDATE_STAGE, VALIDATE_SERVICE) is never confirmed by reading AWS: it ran again.
				if ph != fault.BeforeIntent {
					cut := rows[n-1]
					want := model.StepConfirmed
					switch {
					case ph == fault.AfterIntent, cut.Kind == model.StepPreflight, cut.Kind == model.StepValidateStage, cut.Kind == model.StepValidateService:
						want = model.StepFailed
					}
					if cut.Status != want {
						t.Fatalf("the step cut at %s (%s) was closed %s, want %s", ph, cut.Kind, cut.Status, want)
					}
				}
				// Every function has a service validation with a passed healthcheck of this operation: nothing synthesized one.
				passed := map[string]bool{}
				for _, row := range rows {
					if row.Kind == model.StepValidateService && row.Status == model.StepConfirmed && row.Result == `{"healthcheck":"passed"}` {
						passed[row.Function] = true
					}
				}
				if len(passed) != validations {
					t.Fatalf("functions with a passed VALIDATE_SERVICE = %v", passed)
				}
				st := e.state(t)
				if st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" {
					t.Fatalf("state = %+v", st)
				}
			})
		}
	}
}

// delScenario deletes a function after changing another: the delete needs a validation of this operation behind it.
func delScenario(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.seedService()
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
}

// A plan that deletes a function ends as the uncut deploy when the cut left no step that resume has to close FAILED. When it
// did, X5 refuses a delete behind a ledger with a FAILED step, so the operation cannot be finished forward: resume says so
// BEFORE it runs any step (it does not replay, reach the delete, be refused and restore a validated alias), the service stays
// BLOCKED for rollback or adopt, and the function is still there.
func TestResumeOfAPlanThatDeletesEndsOrBlocksBeforeAnyStep(t *testing.T) {
	ref, h := delScenario(t)
	_, res, err := executeSha(t, ref, ref.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	total := len(ref.steps(t, res.OpID))
	succeeded, blocked := 0, 0
	for n := 1; n <= total; n++ {
		for _, ph := range fault.Phases {
			t.Run(fmt.Sprintf("step%02d_%s", n, ph), func(t *testing.T) {
				e, h := delScenario(t)
				hook, _ := faults.NewCutHook(fmt.Sprintf("%d:%s", n, ph), func(step string, p fault.Phase) error { panic(cutPanic{step, string(p)}) })
				restore := faults.Install(hook)
				t.Cleanup(restore)
				s, died := runUntilCut(t, e, e.execInput(h, "x1"))
				restore()
				if !died {
					t.Fatal("no cut")
				}
				opID := s.r.opID
				e.die(s)
				stepsBefore := len(e.steps(t, opID))
				in, _ := e.resumeInput(t, h)
				rep, err := Resume(t.Context(), e.shaDeps(), in)
				switch rep.Result {
				case "SUCCEEDED":
					succeeded++
					if _, gerr := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: ptr(e.names["old"])}); gerr == nil {
						t.Fatal("the function was not deleted")
					}
					if e.state(t).Generation != 2 {
						t.Fatalf("state = %+v", e.state(t))
					}
				case "BLOCKED":
					blocked++
					var nc *LedgerNotCleanError
					if !errors.As(err, &nc) || rep.Reason != string(model.BlockCheckFailed) {
						t.Fatalf("err = %v, report = %+v", err, rep)
					}
					op := e.op(t, opID)
					if op.Status != model.OpBlocked || op.BlockedStep != nc.Step || e.state(t).Availability != model.AvailabilityBlocked {
						t.Fatalf("op = %+v", op)
					}
					// Only the takeover was written: no step ran, the function is there, no alias was restored.
					if got := len(e.steps(t, opID)); got > stepsBefore+2 { // the pending step closed in place, plus the TAKEOVER
						t.Fatalf("resume ran %d step(s) before refusing", got-stepsBefore)
					}
					if _, gerr := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: ptr(e.names["old"])}); gerr != nil {
						t.Fatalf("the function was deleted: %v", gerr)
					}
				default:
					t.Fatalf("report = %+v (%v)", rep, err)
				}
			})
		}
	}
	if succeeded == 0 || blocked == 0 {
		t.Fatalf("the scenario must cover both outcomes: %d succeeded, %d blocked", succeeded, blocked)
	}
}

// dyingBaseline kills the process right after the baseline of a generation was stored: the close never happens.
type dyingBaseline struct {
	baseline.Baseline
	generation int64
	stored     *baseline.Ref // the Ref of the Put the process died after
}

func (d dyingBaseline) Put(ctx context.Context, service, stage string, generation int64, snap model.Snapshot) (baseline.Ref, error) {
	ref, err := d.Baseline.Put(ctx, service, stage, generation, snap)
	if err == nil && generation == d.generation {
		if d.stored != nil {
			*d.stored = ref
		}
		panic(cutPanic{"baseline", "after_put"})
	}
	return ref, err
}

// A process that died between the write of the new baseline and the close: the key is content-addressed, so resume Puts the
// same content again (the same key, one object: idempotent) and closes pointing at it.
func TestResumePutsTheSameBaselineAgainAfterACutBetweenThePutAndTheClose(t *testing.T) {
	e, h := cutScenario(t)
	deps := e.shaDeps()
	var stored baseline.Ref
	deps.Baseline = dyingBaseline{Baseline: e.bl, generation: 2, stored: &stored}
	s, err := Run(t.Context(), deps, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	died := func() (died bool) {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(cutPanic); !ok {
					panic(r)
				}
				died = true
			}
		}()
		_, _ = s.Execute()
		return false
	}()
	if !died {
		t.Fatal("the process was not cut")
	}
	opID := s.r.opID
	e.die(s)
	key := baseline.Key(rService, rStage, 2, stored.SHA256)
	if n := e.baselineWrites(key); n != 1 {
		t.Fatalf("setup: baseline 2 written %d times", n)
	}
	validations := func() (n int) {
		for _, row := range e.steps(t, opID) {
			if row.Kind == model.StepValidateService {
				n++
			}
		}
		return n
	}
	validated := validations()
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.shaDeps(), in)
	if err != nil || rep.Result != "SUCCEEDED" || rep.ClosedGeneration != 2 {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	if got := validations(); got != validated || validated != 3 {
		t.Fatalf("VALIDATE_SERVICE rows: %d before the resume, %d after: a validation of this operation that passed is not run again", validated, got)
	}
	st := e.state(t)
	if n := e.baselineWrites(key); n != 1 {
		t.Fatalf("baseline 2 was written %d times", n)
	}
	if st.BaselineRef != stored.URI || st.BaselineSHA256 != stored.SHA256 {
		t.Fatalf("STATE points at %s (%s), not at the stored baseline %s (%s)", st.BaselineRef, st.BaselineSHA256, stored.URI, stored.SHA256)
	}
	if _, err := e.bl.Get(t.Context(), rService, rStage, refOf(st)); err != nil {
		t.Fatalf("STATE points at a baseline that cannot be read: %v", err)
	}
	if op := e.op(t, opID); op.Status != model.OpSucceeded {
		t.Fatalf("op = %+v", op)
	}
}

// If somebody changes AWS after the process died with the new baseline already stored, resume must not close over it (that would record a
// state nobody deployed): the drift check of the resume (L3 against the baseline of the generation, H1) blocks it before any step, the
// STATE keeps pointing at the old baseline and no new baseline object is written. The stored baseline of the dead attempt is never
// referenced: with the content-addressed key (contract-13) nothing adopts it, so the drift check is the only guard and this is its test.
func TestResumeBlocksDriftAfterACutBetweenThePutAndTheCloseAndDoesNotClose(t *testing.T) {
	e, h := cutScenario(t)
	deps := e.shaDeps()
	deps.Baseline = dyingBaseline{Baseline: e.bl, generation: 2}
	s, err := Run(t.Context(), deps, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = s.Execute()
	}()
	opID := s.r.opID
	e.die(s)
	// Someone changes a function by hand.
	if _, err := e.lam.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: ptr(e.names["b"]), ReservedConcurrentExecutions: ptr(int32(9))}); err != nil {
		t.Fatal(err)
	}
	before := e.state(t)
	e.markObjects()
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.shaDeps(), in)
	if rep.Result != "BLOCKED" || !errors.Is(err, alias.ErrAliasDrift) || rep.Reason != string(model.BlockDrift) {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	st := e.state(t)
	if st.Generation != 1 || st.Availability != model.AvailabilityBlocked || st.BaselineRef != before.BaselineRef || st.BaselineSHA256 != before.BaselineSHA256 {
		t.Fatalf("state = %+v (was %+v)", st, before)
	}
	e.requireNoNewObjects(t, "a resume blocked by drift")
	if op := e.op(t, opID); op.Status != model.OpBlocked || op.BlockReason != model.BlockDrift {
		t.Fatalf("op = %+v", op)
	}
}

// The final check of the close is not optional either when the process died AFTER its last step (the new baseline already stored): somebody changes
// a field the operation itself set (reserved concurrency of a, which has its own UPDATE_UNPUBLISHED_FIELD row, so the drift check lets it
// pass), and when the resume gets to the end AWS is not what the package asks. It does not close, whatever the dead attempt stored.
func TestResumeDoesNotCloseOverAFieldChangedAfterTheLastStep(t *testing.T) {
	e, h := cutScenario(t)
	deps := e.shaDeps()
	deps.Baseline = dyingBaseline{Baseline: e.bl, generation: 2}
	s, err := Run(t.Context(), deps, e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = s.Execute()
	}()
	opID := s.r.opID
	e.die(s)
	if _, err := e.lam.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: ptr(e.names["a"]), ReservedConcurrentExecutions: ptr(int32(9))}); err != nil {
		t.Fatal(err)
	}
	before := e.state(t)
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.shaDeps(), in)
	var fe *FinalStateError
	if rep.Result != "BLOCKED" || !errors.As(err, &fe) {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	if st := e.state(t); st.Generation != 1 || st.BaselineRef != before.BaselineRef || e.op(t, opID).Status != model.OpBlocked {
		t.Fatalf("state = %+v", st)
	}
}

// cutAt runs the scenario until the cut and returns the environment, the package, the operation and the step the cut left.
func cutAt(t *testing.T, n int, ph fault.Phase) (e *env, h, opID string) {
	t.Helper()
	e, h = cutScenario(t)
	hook, err := faults.NewCutHook(fmt.Sprintf("%d:%s", n, ph), func(step string, p fault.Phase) error { panic(cutPanic{step, string(p)}) })
	if err != nil {
		t.Fatal(err)
	}
	restore := faults.Install(hook)
	t.Cleanup(restore)
	s, died := runUntilCut(t, e, e.execInput(h, "x1"))
	restore()
	if !died {
		t.Fatal("no cut")
	}
	e.die(s)
	return e, h, s.r.opID
}

// CREATE_FUNCTION is resolved with X5's STRICT verifier: a function that exists with the name but not as the package asks
// (somebody else's) is "not applied", never confirmed (X2's lenient verifier would confirm it), and creating over it is drift.
func TestResumeResolvesCreateFunctionWithTheStrictVerifier(t *testing.T) {
	e, h, opID := cutAt(t, 1, fault.AfterCall) // step 1 is CREATE_FUNCTION of c: AWS created it
	name := rService + "-" + rStage + "-c"
	if _, err := e.lam.UpdateFunctionConfiguration(t.Context(), &lambdaUpdate{FunctionName: &name, MemorySize: ptr(int32(512))}); err != nil {
		t.Fatal(err)
	}
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.shaDeps(), in)
	var rc *ResumeConflictError
	if rep.Result != "BLOCKED" || rep.Reason != string(model.BlockDrift) || !errors.As(err, &rc) {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	rows := e.steps(t, opID)
	if rows[0].Kind != model.StepCreateFunction || rows[0].Status != model.StepFailed {
		t.Fatalf("the pending CREATE_FUNCTION = %+v, want FAILED (the function is not what was asked)", rows[0])
	}
	out, gerr := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: &name})
	if gerr != nil || *out.Configuration.MemorySize != 512 {
		t.Fatalf("the function was touched: %v", gerr)
	}
}

// failingLambda cannot read functions: AWS cannot say what the step did.
type failingLambda struct{ awsapi.Lambda }

func (failingLambda) GetFunction(context.Context, *lambda.GetFunctionInput, ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return nil, errors.New("connection reset")
}

// When AWS cannot say what the pending step did, resume does not guess: it leaves the step as it was, blocks with
// AWS_RESULT_UNKNOWN naming it, and runs nothing else.
func TestResumeBlocksWhenAwsCannotSayWhatTheStepDid(t *testing.T) {
	e, h, opID := cutAt(t, 5, fault.AfterCall) // step 5 is UPDATE_CODE of a
	deps := e.shaDeps()
	deps.Clients.Lambda = failingLambda{deps.Clients.Lambda}
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), deps, in)
	var be *BlockedError
	if rep.Result != "BLOCKED" || rep.Reason != string(model.BlockAWSResultUnknown) || !errors.As(err, &be) {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	rows := e.steps(t, opID)
	if rows[4].Kind != model.StepUpdateCode || rows[4].Status != model.StepIntent {
		t.Fatalf("the pending step = %+v, want it untouched", rows[4])
	}
	if op := e.op(t, opID); op.BlockedStep != 5 || op.Status != model.OpBlocked {
		t.Fatalf("op = %+v", op)
	}
	if len(rows) != 6 { // the 5 of the cut and the TAKEOVER
		t.Fatalf("resume wrote more steps: %d", len(rows))
	}
}

// The alias baseline is the one the first run recorded. One that was never recorded, with an alias already moved in
// the ledger, cannot be rebuilt (reading it now would say BlueVersion=green): a person decides.
func TestResumeNeverRecomputesTheAliasBaseline(t *testing.T) {
	e, h, opID := cutAt(t, 9, fault.AfterCall) // step 9: the alias of a moved to 50%
	row, err := e.store.GetFunction(t.Context(), rPK, opID, "a")
	if err != nil || row.BlueVersion == "" {
		t.Fatalf("setup: %+v %v", row, err)
	}
	// The recorded baseline is used as it is: a resume that recomputed it would read the split alias and refuse.
	in, _ := e.resumeInput(t, h)
	if rep, err := Resume(t.Context(), e.shaDeps(), in); err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	// Now the same cut with the baseline erased from the row.
	e, h, opID = cutAt(t, 9, fault.AfterCall)
	row, _ = e.store.GetFunction(t.Context(), rPK, opID, "a")
	if err := e.store.Do(t.Context(), store.UpdateRow(model.Key{PK: rPK, SK: model.FunctionSK(opID, "a")}, row.Revision,
		[]store.Change{store.Set("classification", row.Classification), store.Remove("blueVersion"), store.Remove("trafficClass")})); err != nil {
		t.Fatal(err)
	}
	in, _ = e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.shaDeps(), in)
	var lost *BaselineLostError
	if !errors.As(err, &lost) || rep.Result != "BLOCKED" || rep.Reason != string(model.BlockManualIntervention) {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
}

// R2's takeover writes a TAKEOVER row AFTER the pending step, so engine.Last() is the TAKEOVER and Engine.Resolve would find
// "nothing to resolve" for ever. Resume closes the pending step by seq (a temporary engine over the ledger up to that step), with
// no change to the engine or to R2: the pending row is closed in place and the TAKEOVER row stays right behind it.
func TestResumeClosesAPendingStepThatTheTakeoverRowCovered(t *testing.T) {
	for _, ph := range []fault.Phase{fault.AfterIntent, fault.AfterCall} {
		e, h, opID := cutAt(t, 5, ph) // UPDATE_CODE of a
		in, _ := e.resumeInput(t, h)
		if rep, err := Resume(t.Context(), e.shaDeps(), in); err != nil || rep.Result != "SUCCEEDED" {
			t.Fatalf("%s: %v %+v", ph, err, rep)
		}
		rows := e.steps(t, opID)
		if rows[4].Kind != model.StepUpdateCode || rows[4].Status == model.StepIntent || rows[5].Kind != model.StepTakeover {
			t.Fatalf("%s: rows 5 and 6 = %+v / %+v", ph, rows[4], rows[5])
		}
	}
}

func executeSha(t *testing.T, e *env, in Input) (*Session, *Result, error) {
	t.Helper()
	s, err := Run(t.Context(), e.shaDeps(), in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	return s, res, err
}

// The final check is not optional: if AWS no longer has what the package asks when the last step is done, the operation does not close.
func TestResumeDoesNotCloseOnAFinalStateThatIsNotGood(t *testing.T) {
	e, h, opID := cutAt(t, 23, fault.AfterCall) // the last service validation
	if _, err := e.lam.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: ptr(e.names["a"]), ReservedConcurrentExecutions: ptr(int32(9))}); err != nil {
		t.Fatal(err)
	}
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.shaDeps(), in)
	var fe *FinalStateError
	if rep.Result != "BLOCKED" || !errors.As(err, &fe) {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	if st := e.state(t); st.Generation != 1 || e.op(t, opID).Status != model.OpBlocked {
		t.Fatalf("state = %+v", st)
	}
}
