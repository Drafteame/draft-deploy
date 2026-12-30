package recover

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// twoReleases is a service of functions a and b at generation 2: the onboarding (version 1) and
// one release (version 2), the one that turns out to be broken.
func twoReleases(t *testing.T) *rbFx {
	t.Helper()
	f := newRBFx(t, "a", "b")
	if g := f.release(rvRelease{op: "op-B", sha: rvSHA1}); g != 2 {
		t.Fatalf("release closed generation %d, want 2", g)
	}
	return f
}

func TestRevertWholeServiceToThePreviousGeneration(t *testing.T) {
	f := twoReleases(t)
	if f.alias("a") != "2" || f.alias("b") != "2" {
		t.Fatalf("aliases %s/%s before the revert, want 2/2", f.alias("a"), f.alias("b"))
	}
	res, err := f.revert(nil)
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	f.requireReverted(t, res, res.OpID, 2, 1)
	for _, k := range []string{"a", "b"} {
		if v := f.alias(k); v != "1" {
			t.Fatalf("alias of %s = %s, want the version of generation 1", k, v)
		}
	}
	if got := strings.Join(res.Moved, ","); got != rbName("a")+","+rbName("b") && got != rbName("b")+","+rbName("a") {
		t.Fatalf("Moved = %v", res.Moved)
	}
	steps := f.stepsOf(res.OpID)
	if countMoves(steps, rbName("a")) != 1 || countMoves(steps, rbName("b")) != 1 {
		t.Fatalf("ledger = %+v, want one confirmed UPDATE_ALIAS per function", steps)
	}
	// No healthcheck is configured: said, not an error.
	if !hasWarning(res.Warnings, "no healthcheck is configured") {
		t.Fatalf("warnings = %v", res.Warnings)
	}
	// The next generation holds what AWS has: every function on version 1, 100%.
	doc := f.currentBaseline()
	for _, k := range []string{"a", "b"} {
		if r := doc.Snapshot.Functions[k].AliasRouting; !reflect.DeepEqual(r, map[string]float64{"1": 1}) {
			t.Fatalf("baseline of %s routes %v, want version 1 only", k, r)
		}
	}
}

func TestRevertNextDeployFindsNoDrift(t *testing.T) {
	f := twoReleases(t)
	if _, err := f.revert(nil); err != nil {
		t.Fatalf("revert: %v", err)
	}
	doc := f.currentBaseline()
	var targets []observe.Target
	for _, k := range f.keys {
		targets = append(targets, observe.Target{Key: k, Name: rbName(k)})
	}
	now, err := observe.Observe(t.Context(), f.lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	if rep := planner.DetectDrift(&doc.Snapshot, now); rep.Drifted() {
		t.Fatalf("the next deploy would read the revert as drift: %+v", rep)
	}
	// And it is the OBSERVED state, not a copy of the old baseline: it differs from generation 1's
	// document in the RevisionIds (the aliases were moved twice since).
	if reflect.DeepEqual(doc.Snapshot, f.baseSnap) {
		t.Fatal("the new baseline is a copy of the old one, not the observed state")
	}
}

func TestRevertOneFunctionMovesOnlyItAndCarriesTheRestOver(t *testing.T) {
	f := twoReleases(t)
	before := f.currentBaseline()
	res, err := f.revert(func(in *RevertInput) { in.Function = "a" })
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	f.requireReverted(t, res, res.OpID, 2, 1)
	if f.alias("a") != "1" || f.alias("b") != "2" {
		t.Fatalf("aliases a=%s b=%s, want 1 and 2", f.alias("a"), f.alias("b"))
	}
	if op := f.revertOp(res.OpID); op.RevertFunction != "a" {
		t.Fatalf("OP.RevertFunction = %q", op.RevertFunction)
	}
	if countMoves(f.stepsOf(res.OpID), rbName("b")) != 0 {
		t.Fatal("the function that was not selected has a move in the ledger")
	}
	after := f.currentBaseline()
	if !reflect.DeepEqual(after.Snapshot.Functions["b"], before.Snapshot.Functions["b"]) {
		t.Fatal("b was not carried over untouched")
	}
	if r := after.Snapshot.Functions["a"].AliasRouting; !reflect.DeepEqual(r, map[string]float64{"1": 1}) {
		t.Fatalf("baseline of a routes %v", r)
	}
}

func TestRevertToGenerationAndToSHA(t *testing.T) {
	f := twoReleases(t) // generation 2, commit sha1
	f.release(rvRelease{op: "op-C", sha: rvSHA2})
	// Default: the generation before the current one (2, version 2).
	if res, err := f.revert(nil); err != nil || res.ToGeneration != 2 || f.alias("a") != "2" {
		t.Fatalf("default: res = %+v, err = %v, alias a = %s", res, err, f.alias("a"))
	}
	// --to-generation 1 and --to-sha both name a generation: back to version 1, then to the release of sha1.
	if res, err := f.revert(func(in *RevertInput) { in.ToGeneration = 1 }); err != nil || res.ToGeneration != 1 || f.alias("a") != "1" {
		t.Fatalf("--to-generation: res = %+v, err = %v, alias a = %s", res, err, f.alias("a"))
	}
	res, err := f.revert(func(in *RevertInput) { in.ToSHA = rvSHA1 })
	if err != nil || res.ToGeneration != 2 || f.alias("a") != "2" || f.alias("b") != "2" {
		t.Fatalf("--to-sha: res = %+v, err = %v, aliases %s/%s", res, err, f.alias("a"), f.alias("b"))
	}
	if res.ClosedGeneration != 6 {
		t.Fatalf("closed generation %d, want 6 (every revert is a new generation)", res.ClosedGeneration)
	}
}

func TestRevertToSHARefusesWhatItCannotResolve(t *testing.T) {
	f := twoReleases(t)
	f.release(rvRelease{op: "op-B2", sha: rvSHA1}) // the same commit closed twice: generations 2 and 3
	for name, tc := range map[string]struct {
		sha  string
		want []string
	}{
		"absent":    {strings.Repeat("9", 40), []string{"no closed, successful deploy of commit " + strings.Repeat("9", 40)}},
		"ambiguous": {rvSHA1, []string{"2 times", "generations 2, 3", "--to-generation"}},
	} {
		t.Run(name, func(t *testing.T) {
			before := f.db.writes.Load()
			_, err := f.revert(func(in *RevertInput) { in.ToSHA = tc.sha })
			if !errors.Is(err, ErrRevertTarget) {
				t.Fatalf("err = %v, want ErrRevertTarget", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("err = %v, want it to say %q", err, w)
				}
			}
			if f.db.writes.Load() != before || f.state().ActiveOperationID != "" {
				t.Fatal("a target that cannot be resolved must write nothing")
			}
		})
	}
}

func TestRevertToSHAIgnoresOperationsThatDidNotClose(t *testing.T) {
	f := twoReleases(t)
	// A deploy of another commit that is BLOCKED is not a release to go back to; the error names what exists.
	f.startDeployAt(2, map[string]model.Classification{"a": model.ClassCodeOnly})
	other := strings.Repeat("7", 40)
	if err := f.old.Transact(t.Context(), store.UpdateRow(model.Key{PK: rbPK, SK: model.OpSK(rbOp)}, 1, []store.Change{store.Set("releaseSha", other)})); err != nil {
		t.Fatal(err)
	}
	f.block()
	// Free the service again: the operation ends ROLLED_BACK, final but not a deploy that closed successfully.
	if _, err := f.rollback("exec-rb"); err != nil {
		t.Fatal(err)
	}
	_, err := f.revert(func(in *RevertInput) { in.ToSHA = other })
	if !errors.Is(err, ErrRevertTarget) || !strings.Contains(err.Error(), "found only: "+rbOp) {
		t.Fatalf("err = %v, want ErrRevertTarget naming %s", err, rbOp)
	}
}

func TestRevertMissingVersionAbortsWithoutWritingToAWS(t *testing.T) {
	f := twoReleases(t)
	// The prune step removed version 1 of b.
	if _, err := f.lam.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(rbName("b")), Qualifier: aws.String("1")}); err != nil {
		t.Fatal(err)
	}
	lw, objects, stBefore := f.lambdaWrites(), f.s3.ObjectCount("pkg"), f.state()
	res, err := f.revert(nil)
	var re *RevertRefusedError
	if !errors.Is(err, ErrRevertRefused) || !errors.As(err, &re) {
		t.Fatalf("err = %v, want ErrRevertRefused", err)
	}
	if len(re.Problems) != 1 || !strings.Contains(re.Problems[0], rbName("b")) || !strings.Contains(re.Problems[0], "version 1") {
		t.Fatalf("problems = %v, want the function and the version", re.Problems)
	}
	if f.lambdaWrites() != lw || f.s3.ObjectCount("pkg") != objects {
		t.Fatalf("a refused revert wrote to AWS: lambda writes %d -> %d, S3 objects %d -> %d", lw, f.lambdaWrites(), objects, f.s3.ObjectCount("pkg"))
	}
	if f.alias("a") != "2" || f.alias("b") != "2" {
		t.Fatal("an alias moved")
	}
	op := f.revertOp(res.OpID)
	if op.Status != model.OpFailed || op.FailReason != model.FailPreflightRefused || op.Phase != model.PhaseDone {
		t.Fatalf("OP = %s/%s, want FAILED/PREFLIGHT_REFUSED", op.Status, op.FailReason)
	}
	if countMoves(f.stepsOf(res.OpID), "") != 0 || len(f.stepsOf(res.OpID)) != 0 {
		t.Fatalf("the ledger of a refused revert must hold no step: %+v", f.stepsOf(res.OpID))
	}
	st := f.state()
	if st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Generation != 2 || st.BaselineRef != stBefore.BaselineRef {
		t.Fatalf("STATE = %+v, want the service free at generation 2 with the same baseline", st)
	}
	// The service is free: the next revert (of another generation) or deploy can start.
	if _, err := f.revert(func(in *RevertInput) { in.Function = "a" }); err != nil {
		t.Fatalf("after the refusal the service must be usable: %v", err)
	}
}

// rvHashLambda reports another code hash for one qualified version: the version was republished with other code.
type rvHashLambda struct {
	*fakes.Lambda
	function, version string
}

func (h *rvHashLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := h.Lambda.GetFunction(ctx, in, o...)
	if err == nil && aws.ToString(in.FunctionName) == h.function && aws.ToString(in.Qualifier) == h.version && out.Configuration != nil {
		c := *out.Configuration
		c.CodeSha256 = aws.String("bm90LXRoZS1zYW1lLWNvZGU=")
		out = &lambda.GetFunctionOutput{Configuration: &c, Code: out.Code}
	}
	return out, err
}

func TestRevertCodeHashMismatchAbortsWithoutMovingAnything(t *testing.T) {
	f := twoReleases(t)
	d := f.revertDeps()
	h := &rvHashLambda{Lambda: f.lam, function: rbName("a"), version: "1"}
	d.Clients.Reader = h
	lw := f.lambdaWrites()
	res, err := Revert(t.Context(), d, f.revertIn(f.owner("exec-rv")))
	var re *RevertRefusedError
	if !errors.As(err, &re) || len(re.Problems) != 1 || !strings.Contains(re.Problems[0], rbName("a")) || !strings.Contains(re.Problems[0], "code hash") {
		t.Fatalf("err = %v, want a refusal naming %s and the code hash", err, rbName("a"))
	}
	if f.lambdaWrites() != lw || f.alias("a") != "2" || f.alias("b") != "2" {
		t.Fatal("a mismatch must not move any alias, not even the function that matched")
	}
	if op := f.revertOp(res.OpID); op.Status != model.OpFailed {
		t.Fatalf("OP = %s, want FAILED", op.Status)
	}
}

func TestRevertRefusesABusyOrBlockedServiceWithoutWriting(t *testing.T) {
	t.Run("busy", func(t *testing.T) {
		f := newRBFx(t, "a", "b")
		f.release(rvRelease{op: "op-B", sha: rvSHA1})
		f.startDeployAt(2, map[string]model.Classification{"a": model.ClassCodeOnly}) // a live deploy holds the lease
		before := f.db.writes.Load()
		_, err := f.revert(nil)
		if !errors.Is(err, ErrRevertBusy) {
			t.Fatalf("err = %v, want ErrRevertBusy", err)
		}
		f.requireUntouched(t, before)
	})
	t.Run("blocked", func(t *testing.T) {
		f := newRBFx(t, "a", "b")
		f.release(rvRelease{op: "op-B", sha: rvSHA1})
		f.startDeployAt(2, map[string]model.Classification{"a": model.ClassCodeOnly})
		f.step(model.StepValidateStage, model.StepFailed, map[string]any{"alias": "live", "function": rbName("a"), "kind": "stage", "version": "3"})
		f.block()
		before := f.db.writes.Load()
		_, err := f.revert(nil)
		var be *RevertBlockedError
		if !errors.Is(err, ErrRevertBlocked) || !errors.As(err, &be) || be.Reason != model.BlockCheckFailed || be.OpID != rbOp {
			t.Fatalf("err = %v, want ErrRevertBlocked naming %s and its reason", err, rbOp)
		}
		if !strings.Contains(err.Error(), "rollback") || !strings.Contains(err.Error(), "adopt") {
			t.Fatalf("err = %v, want it to point at rollback and adopt", err)
		}
		f.requireUntouched(t, before)
	})
}

func TestRevertRefusesWhatIsNotAValidTarget(t *testing.T) {
	f := twoReleases(t)
	for name, tc := range map[string]struct {
		mod  func(*RevertInput)
		want string
	}{
		"both targets":         {func(in *RevertInput) { in.ToGeneration, in.ToSHA = 1, rvSHA1 }, "not both"},
		"a short sha":          {func(in *RevertInput) { in.ToSHA = "abc1234" }, "full 40"},
		"the current one":      {func(in *RevertInput) { in.ToGeneration = 2 }, "already at generation 2"},
		"a future one":         {func(in *RevertInput) { in.ToGeneration = 9 }, "does not exist yet"},
		"a function not there": {func(in *RevertInput) { in.Function = "nope" }, `function "nope" did not exist at generation 1 (it had: a, b)`},
		"a negative one":       {func(in *RevertInput) { in.ToGeneration = -1 }, "generation number"},
	} {
		t.Run(name, func(t *testing.T) {
			before := f.db.writes.Load()
			_, err := f.revert(tc.mod)
			if !errors.Is(err, ErrRevertInput) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrRevertInput saying %q", err, tc.want)
			}
			if f.db.writes.Load() != before {
				t.Fatal("a refusal must write nothing")
			}
		})
	}
	t.Run("no earlier generation", func(t *testing.T) {
		g1 := newRBFx(t, "a")
		_, err := g1.revert(nil)
		if !errors.Is(err, ErrRevertInput) || !strings.Contains(err.Error(), "no earlier generation") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestRevertAmbiguousBaselineIsAnError(t *testing.T) {
	f := twoReleases(t)
	// A close that failed after its Put left a second object for generation 1 (the onboarding has no OP row: listing).
	snap := f.baseSnap
	fs := snap.Functions["a"]
	fs.Tags = map[string]string{"stray": "1"}
	snap.Functions = map[string]model.FunctionSnapshot{"a": fs, "b": snap.Functions["b"]}
	if _, err := f.bl.Put(t.Context(), "svc", "dev", 1, snap); err != nil {
		t.Fatal(err)
	}
	_, err := f.revert(nil)
	if !errors.Is(err, ErrRevertTarget) || !errors.Is(err, baseline.ErrAmbiguous) || !strings.Contains(err.Error(), "baselines/svc/dev/1-") {
		t.Fatalf("err = %v, want ErrRevertTarget wrapping ErrAmbiguous and naming the keys", err)
	}
	if f.alias("a") != "2" {
		t.Fatal("an ambiguous baseline must move nothing")
	}
}

func TestRevertHealthcheckFailureClosesAndNamesTheFunction(t *testing.T) {
	f := twoReleases(t)
	f.lam.SetInvokeHandler(rbName("b"), "1", func(string, []byte) (fakes.InvokeResult, error) {
		return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"` + rbSecret + `"}`)}, nil
	})
	res, err := f.revert(func(in *RevertInput) { in.FunctionHealth = healthOn("a", "b") })
	var ue *RevertUnhealthyError
	if !errors.Is(err, ErrRevertUnhealthy) || !errors.As(err, &ue) {
		t.Fatalf("err = %v, want ErrRevertUnhealthy", err)
	}
	f.requireReverted(t, res, res.OpID, 2, 1) // closed: the exit code is 6, the revert stands
	if len(res.Unhealthy) != 1 || !strings.HasPrefix(res.Unhealthy[0], rbName("b")+": function error Unhandled") {
		t.Fatalf("Unhealthy = %v", res.Unhealthy)
	}
	if strings.Contains(err.Error(), rbSecret) || f.alias("a") != "1" || f.alias("b") != "1" {
		t.Fatal("the body leaked or an alias was moved again")
	}
	if n := f.lam.CallCount("UpdateAlias") - 2; n != 2 { // 2 for the seed release
		t.Fatalf("UpdateAlias called %d times by the revert, want 2: an unhealthy function must not move anything again", n)
	}
}

// What the snapshot cannot say is said from the ledger; what it can say is compared with AWS.
func TestRevertWarnsAboutWhatItDoesNotRevert(t *testing.T) {
	f := newRBFx(t, "a", "b")
	two := int32(20)
	f.release(rvRelease{op: "op-B", sha: rvSHA1, triggers: "sha256:d1", apiHash: "h1", reserved: &two})
	f.release(rvRelease{op: "op-C", sha: rvSHA2, newFn: "c"})
	res, err := f.revert(func(in *RevertInput) { in.ToGeneration = 1 })
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	f.requireReverted(t, res, res.OpID, 3, 1) // exit code 0: a warning is not a failure
	for name, parts := range map[string][]string{
		"triggers of a":             {"generation 2", "op-B", "changed the desired triggers of " + rbName("a") + " since generation 1", "event source mappings, filters and batch sizes"},
		"triggers of b":             {"generation 2", "changed the desired triggers of " + rbName("b")},
		"the HTTP API":              {"generation 2", "changed the desired routes and integrations of the HTTP API svc-api", "routes, integrations and stage"},
		"reserved concurrency":      {"function " + rbName("a"), "reserved concurrency was no limit at generation 1 and is 20 now"},
		"a function created later":  {"generation 3", "created function(s) " + rbName("c")},
		"carried over, not touched": {rbName("c"), "did not exist at generation 1"},
	} {
		if !hasWarning(res.Warnings, parts...) {
			t.Errorf("no warning for %s (%v) in %q", name, parts, res.Warnings)
		}
	}
	if len(res.Notes) != 0 {
		t.Fatalf("notes = %v: the comparison was possible, so there is nothing to note", res.Notes)
	}
	// c was not touched and is in the new baseline as it was.
	if _, ok := f.currentBaseline().Snapshot.Functions["c"]; !ok || f.alias("c") != "1" {
		t.Fatal("the function created after the target was lost or moved")
	}
}

func TestRevertQuietWhenNothingElseChanged(t *testing.T) {
	f := twoReleases(t)
	res, err := f.revert(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range res.Warnings {
		if !strings.Contains(w, "healthcheck") {
			t.Fatalf("unexpected warning %q", w)
		}
	}
	if len(res.Notes) != 0 {
		t.Fatalf("notes = %v, want none", res.Notes)
	}
}

func TestResumeRefusalNamesRevertForAnInterruptedRevert(t *testing.T) {
	st := model.State{Availability: model.AvailabilityBusy, ActiveOperationID: "op-rv"}
	err := CheckResume(st, model.Op{Kind: model.OpKindRevert, Status: model.OpRunning, Direction: model.DirectionForward})
	if !errors.Is(err, ErrResumeNotDeploy) || !strings.Contains(err.Error(), "draft-deploy revert") {
		t.Fatalf("err = %v, want a refusal that sends the person to `revert`", err)
	}
}

func TestRevertSecondRevertWithoutTargetIsRefusedNamingTheGenerations(t *testing.T) {
	f := twoReleases(t) // generation 2 is the broken release
	res, err := f.revert(nil)
	if err != nil {
		t.Fatal(err)
	}
	f.requireReverted(t, res, res.OpID, 2, 1) // generation 3 holds the state of generation 1
	lw, writes, st := f.lambdaWrites(), f.db.writes.Load(), f.state()
	_, err = f.revert(nil)
	var re *RevertRefusedError
	if !errors.Is(err, ErrRevertRefused) || !errors.As(err, &re) {
		t.Fatalf("err = %v, want ErrRevertRefused", err)
	}
	for _, w := range []string{"generation 3 was reverted from generation 2", "went back to generation 1", "pass --to-generation 1"} {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("err = %v, want %q", err, w)
		}
	}
	if f.lambdaWrites() != lw || f.db.writes.Load() != writes || f.state().Generation != st.Generation || f.alias("a") != "1" {
		t.Fatal("a refused second revert must write nothing")
	}
	// Explicit targets still work, including the one the message names.
	if res, err := f.revert(func(in *RevertInput) { in.ToGeneration = 2 }); err != nil || f.alias("a") != "2" {
		t.Fatalf("explicit target: res = %+v, err = %v", res, err)
	}
}

// listCountingS3 counts the listings the baseline store makes.
type listCountingS3 struct {
	*fakes.S3
	lists int
}

func (c *listCountingS3) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, o ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	c.lists++
	return c.S3.ListObjectsV2(ctx, in, o...)
}

// forgetBaselineRef makes the operation that closed generation gen look like one closed before contract-16.
func (f *rbFx) forgetBaselineRef(gen int64) {
	f.t.Helper()
	ops, err := f.st.ListOpsClosedAt(f.t.Context(), rbPK, gen)
	if err != nil || len(ops) != 1 {
		f.t.Fatalf("ops of generation %d: %v, %v", gen, ops, err)
	}
	if ops[0].BaselineRef == "" {
		f.t.Fatal("the close did not record the baseline (contract-16)")
	}
	if err := f.st.Do(f.t.Context(), store.UpdateRow(ops[0].Key, ops[0].Revision, []store.Change{store.Set("phase", model.PhaseDone), store.Remove("baselineRef"), store.Remove("baselineSha256")})); err != nil {
		f.t.Fatal(err)
	}
}

// strayBaseline puts a second object under the prefix of generation gen (what a close that failed after its Put leaves).
func (f *rbFx) strayBaseline(gen int64) {
	f.t.Helper()
	doc := f.baselineOf(gen)
	fs := doc.Snapshot.Functions["a"]
	fs.Tags = map[string]string{"stray": "1"}
	doc.Snapshot.Functions["a"] = fs
	if _, err := f.bl.Put(f.t.Context(), "svc", "dev", gen, doc.Snapshot); err != nil {
		f.t.Fatal(err)
	}
}

// baselineOf reads the baseline of a past generation through the OP row that closed it.
func (f *rbFx) baselineOf(gen int64) baseline.Doc {
	f.t.Helper()
	ops, err := f.st.ListOpsClosedAt(f.t.Context(), rbPK, gen)
	if err != nil || len(ops) != 1 {
		f.t.Fatalf("ops of generation %d: %v, %v", gen, ops, err)
	}
	d, err := f.bl.Get(f.t.Context(), "svc", "dev", baseline.Ref{URI: ops[0].BaselineRef, SHA256: ops[0].BaselineSHA256})
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

func (f *rbFx) revertToCountingLists(gen int64) (*listCountingS3, RevertResult, error) {
	c := &listCountingS3{S3: f.s3}
	d := f.revertDeps()
	d.Baseline = baseline.NewS3(c, "pkg")
	in := f.revertIn(f.owner("exec-rv"))
	in.ToGeneration = gen
	res, err := Revert(f.t.Context(), d, in)
	return c, res, err
}

// threeReleases: generations 2 (release B) and 3 (release C); revert goes back to generation 2.
func threeReleases(t *testing.T) *rbFx {
	t.Helper()
	f := twoReleases(t)
	f.release(rvRelease{op: "op-C", sha: rvSHA2})
	return f
}

func TestRevertUsesTheBaselineRecordedInTheOPRowAndNeverListsS3(t *testing.T) {
	f := threeReleases(t)
	f.strayBaseline(2) // an orphan in the same generation: a listing would be ambiguous
	c, res, err := f.revertToCountingLists(2)
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	if c.lists != 0 {
		t.Fatalf("S3 was listed %d times: the OP row records the baseline", c.lists)
	}
	f.requireReverted(t, res, res.OpID, 3, 2)
	if f.alias("a") != "2" {
		t.Fatalf("alias a = %s, want the version of generation 2", f.alias("a"))
	}
}

func TestRevertFallsBackToThePrefixSearchForAnOpClosedBeforeContract16(t *testing.T) {
	f := threeReleases(t)
	f.forgetBaselineRef(2)
	c, res, err := f.revertToCountingLists(2)
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	if c.lists != 1 {
		t.Fatalf("S3 listed %d times, want exactly the one fallback listing", c.lists)
	}
	f.requireReverted(t, res, res.OpID, 3, 2)
}

func TestRevertOldOpWithSeveralCandidatesIsAnErrorListingTheKeys(t *testing.T) {
	f := threeReleases(t)
	f.strayBaseline(2) // before forgetting the ref, so the helper can read the real baseline
	f.forgetBaselineRef(2)
	_, _, err := f.revertToCountingLists(2)
	if !errors.Is(err, ErrRevertTarget) || !errors.Is(err, baseline.ErrAmbiguous) || strings.Count(err.Error(), "baselines/svc/dev/2-") < 2 {
		t.Fatalf("err = %v, want ErrRevertTarget with both keys of generation 2", err)
	}
	if f.alias("a") != "3" || f.state().ActiveOperationID != "" {
		t.Fatal("an ambiguous baseline must move and write nothing")
	}
}

func TestCloseRecordsTheBaselineInTheOPRow(t *testing.T) {
	f := twoReleases(t)
	res, err := f.revert(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"op-B", res.OpID} {
		op, st := f.opOf(id), f.state()
		if op.BaselineRef == "" || op.BaselineSHA256 == "" {
			t.Fatalf("%s did not record its baseline: %+v", id, op)
		}
		if id == res.OpID && (op.BaselineRef != st.BaselineRef || op.BaselineSHA256 != st.BaselineSHA256) {
			t.Fatalf("the OP of the last close records %s, STATE has %s", op.BaselineRef, st.BaselineRef)
		}
	}
}

// The warning exists only when the DESIRED configuration changed between the target generation and the current one: a
// deploy that ran the trigger, API and IAM steps again with the same desired values changed nothing.
func TestRevertSaysNothingAboutTriggersAPIOrIAMThatDidNotChange(t *testing.T) {
	f := newRBFx(t, "a", "b")
	f.release(rvRelease{op: "op-B", sha: rvSHA1, triggers: "sha256:d1", apiHash: "h1", iam: "i1"})
	f.release(rvRelease{op: "op-C", sha: rvSHA2, triggers: "sha256:d1", apiHash: "h1", iam: "i1"}) // the steps ran, the config is the same
	res, err := f.revert(func(in *RevertInput) { in.ToGeneration = 2 })
	if err != nil {
		t.Fatal(err)
	}
	f.requireReverted(t, res, res.OpID, 3, 2)
	for _, w := range res.Warnings {
		if !strings.Contains(w, "healthcheck") {
			t.Fatalf("unexpected warning %q: nothing changed in triggers, routes or IAM", w)
		}
	}
	if len(res.Notes) != 0 {
		t.Fatalf("notes = %v, want none: the comparison was possible", res.Notes)
	}
}

func TestRevertWarnsOnlyForWhatChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		c          rvRelease
		want, deny []string
	}{
		"triggers only": {rvRelease{triggers: "sha256:d2", apiHash: "h1", iam: "i1"}, []string{"desired triggers of " + rbName("a")}, []string{"HTTP API", "IAM"}},
		"routes only":   {rvRelease{triggers: "sha256:d1", apiHash: "h2", iam: "i1"}, []string{"desired routes and integrations of the HTTP API svc-api"}, []string{"desired triggers", "IAM"}},
		"iam only":      {rvRelease{triggers: "sha256:d1", apiHash: "h1", iam: "i2"}, []string{"desired IAM permissions"}, []string{"desired triggers", "HTTP API"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRBFx(t, "a", "b")
			f.release(rvRelease{op: "op-B", sha: rvSHA1, triggers: "sha256:d1", apiHash: "h1", iam: "i1"})
			tc.c.op, tc.c.sha = "op-C", rvSHA2
			f.release(tc.c)
			res, err := f.revert(func(in *RevertInput) { in.ToGeneration = 2 })
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.want {
				if !hasWarning(res.Warnings, "generation 3", "op-C", w, "since generation 2") {
					t.Errorf("no warning for %q in %q", w, res.Warnings)
				}
			}
			for _, d := range tc.deny {
				if hasWarning(res.Warnings, d) {
					t.Errorf("a warning about %q although it did not change: %q", d, res.Warnings)
				}
			}
			if len(res.Notes) != 0 {
				t.Fatalf("notes = %v", res.Notes)
			}
		})
	}
}

// With --function only the triggers of that function count.
func TestRevertFunctionScopeIgnoresTheTriggersOfOtherFunctions(t *testing.T) {
	f := newRBFx(t, "a", "b")
	f.release(rvRelease{op: "op-B", sha: rvSHA1, triggers: "sha256:d1"})
	f.release(rvRelease{op: "op-C", sha: rvSHA2, keys: []string{"b"}, triggers: "sha256:d2"}) // only b changed
	res, err := f.revert(func(in *RevertInput) { in.ToGeneration = 2; in.Function = "a" })
	if err != nil {
		t.Fatal(err)
	}
	if hasWarning(res.Warnings, "desired triggers") {
		t.Fatalf("warnings = %q: a did not change", res.Warnings)
	}
}

// A generation whose operation cannot be read from the ledger: the comparison is not possible, and ONLY then a Note says so.
func TestRevertNotesWhenTheLedgerCannotTellWhetherConfigChanged(t *testing.T) {
	f := newRBFx(t, "a", "b")
	f.release(rvRelease{op: "op-B", sha: rvSHA1})
	f.release(rvRelease{op: "op-C", sha: rvSHA2, triggers: "sha256:d1"}) // triggers appear after the target: was there none, or no record?
	// The operation that closed generation 2 (the target) is gone from the ledger.
	if _, err := f.db.DeleteItem(t.Context(), &dynamodb.DeleteItemInput{TableName: aws.String(testTable), Key: map[string]ddbtypes.AttributeValue{
		"PK": &ddbtypes.AttributeValueMemberS{Value: rbPK}, "SK": &ddbtypes.AttributeValueMemberS{Value: model.OpSK("op-B")}}}); err != nil {
		t.Fatal(err)
	}
	res, err := f.revert(func(in *RevertInput) { in.ToGeneration = 2 })
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarning(res.Notes, "could not compare", "generation 2", "not in the ledger") {
		t.Fatalf("notes = %v, want one that says generation 2 cannot be read", res.Notes)
	}
	if hasWarning(res.Warnings, "desired triggers") {
		t.Fatalf("warnings = %q: with no record at the target nothing may be claimed", res.Warnings)
	}
}

// The revert's final check reads the alias right after each move, and AWS can still show the version
// it served before the move: the re-reads settle on the target and the revert closes.
func TestRevertSettlesAStaleAliasReadAfterTheMove(t *testing.T) {
	f := twoReleases(t)
	f.staleReads(2)
	res, err := f.revert(nil)
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	f.requireReverted(t, res, res.OpID, 2, 1)
	for _, k := range []string{"a", "b"} {
		if v := f.alias(k); v != "1" {
			t.Fatalf("alias of %s = %s, want the version of generation 1", k, v)
		}
	}
}

// The aliases have provisioned concurrency: the release and the revert re-provision them, and the
// revert waits for the routing between the two versions to settle.
func TestRevertSettlesTheRoutingOfAProvisionedMove(t *testing.T) {
	t.Parallel()
	f := newRBFxWith(t, provisionAll, "a", "b")
	if g := f.release(rvRelease{op: "op-B", sha: rvSHA1}); g != 2 {
		t.Fatalf("release closed generation %d, want 2", g)
	}
	res, err := f.revert(nil)
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	f.requireReverted(t, res, res.OpID, 2, 1)
	for _, k := range []string{"a", "b"} {
		if v := f.alias(k); v != "1" {
			t.Fatalf("alias of %s = %s, want the version of generation 1", k, v)
		}
	}
}
