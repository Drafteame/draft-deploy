package recover

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Rule: without a reason (or without who adopts) an adoption is rejected before
// anything is read.
func TestAdoptWithoutReasonIsRejectedBeforeAnyRead(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	lease := f.takeLease("exec-2")
	f.db.calls.Store(0)
	f.db.writes.Store(0)
	cases := map[string]func(*AdoptInput){
		"empty reason":    func(in *AdoptInput) { in.Reason = "" },
		"blank reason":    func(in *AdoptInput) { in.Reason = " \t\n" },
		"reason too long": func(in *AdoptInput) { in.Reason = strings.Repeat("x", MaxAdoptReasonBytes+1) },
		"empty actor":     func(in *AdoptInput) { in.Actor = "" },
		"blank actor":     func(in *AdoptInput) { in.Actor = "  " },
		"no lease":        func(in *AdoptInput) { in.Lease = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			in := f.input(lease)
			mutate(&in)
			d := f.deps
			d.Store = forbidStore{AdoptStore: f.st, t: t}
			if _, err := Adopt(t.Context(), d, in); !errors.Is(err, ErrAdoptInput) {
				t.Fatalf("err=%v, want ErrAdoptInput", err)
			}
			if f.aws.callCount() != 0 || f.db.calls.Load() != 0 {
				t.Fatalf("AWS observed %d times, DynamoDB called %d times", f.aws.callCount(), f.db.calls.Load())
			}
		})
	}
	f.untouched(t, model.AvailabilityBlocked)
}

// Rule: with a reason it is signed (who, when, why) and the baseline becomes what
// AWS holds: OP ADOPTED + adoptActor/adoptReason, an ADOPT step, STATE free with
// generation+1 and the new baseline, no lease.
func TestAdoptSignsAndMakesAWSTheBaseline(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	lease := f.takeLease("exec-2")
	f.clock.Advance(time.Second)

	res, err := Adopt(t.Context(), f.deps, f.input(lease))
	if err != nil {
		t.Fatal(err)
	}
	wantURI := "s3://" + adoptBucket + "/" + baseline.Key(adoptSvc, adoptStage, adoptBaseGen+1, res.Baseline.SHA256)
	if res.Generation != adoptBaseGen+1 || res.OperationID != testOpID || res.Baseline.URI != wantURI || res.Free {
		t.Fatalf("result %+v", res)
	}
	st := f.state()
	if st.Availability != model.AvailabilityAvailable || st.Generation != adoptBaseGen+1 || st.BaselineRef != wantURI || st.BaselineSHA256 != res.Baseline.SHA256 ||
		st.ActiveOperationID != "" || st.LeaseOwner != "" || st.LeaseRunID != "" || st.LeaseExpiresAt != 0 {
		t.Fatalf("STATE %+v", st)
	}
	op := f.op(testOpID)
	if op.Status != model.OpAdopted || op.Phase != model.PhaseDone || op.ClosedGeneration != adoptBaseGen+1 ||
		op.AdoptActor != adoptActorS || op.AdoptReason != adoptWhy || op.BlockReason != model.BlockDrift {
		t.Fatalf("OP %+v", op)
	}
	steps := f.steps(testOpID)
	last := steps[len(steps)-1]
	if last.Kind != model.StepAdopt || last.Status != model.StepConfirmed || last.Actor != adoptActorS || last.Reason != adoptWhy ||
		last.ObservedRef != wantURI || last.LeaseEpoch != lease.Epoch || last.SK != model.StepSK(testOpID, 2) {
		t.Fatalf("ADOPT step %+v", last)
	}
	// The baseline is what AWS held: the alias serves v8, not the v7 of generation 3.
	doc, err := f.bl.Get(t.Context(), adoptSvc, adoptStage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Snapshot.Functions["api"]; got.AliasRouting["8"] != 1 || got.Published.RevisionID != "rp-1" || got.Published.EnvKeys[1] != "SECRET" {
		t.Fatalf("baseline function %+v", got)
	}
	// The old baseline is untouched (write-once, history).
	if old, err := f.bl.Get(t.Context(), adoptSvc, adoptStage, f.baseRef); err != nil || old.Snapshot.Functions["api"].AliasRouting["7"] != 1 {
		t.Fatalf("old baseline: %v", err)
	}
}

// Rule: env VALUES are never persisted: not in S3, not in any DynamoDB row.
func TestAdoptNeverPersistsEnvValues(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	lease := f.takeLease("exec-2")
	obs, _ := f.aws.observe(t.Context(), nil)
	if obs.Functions["api"].Published.Env["SECRET"] != adoptSecret {
		t.Fatal("precondition: the observation carries the env value in memory")
	}
	res, err := Adopt(t.Context(), f.deps, f.input(lease))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range f.s3.Versions(adoptBucket, baseline.Key(adoptSvc, adoptStage, res.Generation, res.Baseline.SHA256)) {
		if strings.Contains(string(v.Body), adoptSecret) {
			t.Fatal("the env value reached the baseline in S3")
		}
		if !strings.Contains(string(v.Body), `"envKeys":["A","SECRET"]`) {
			t.Fatalf("the baseline lost the env keys: %s", v.Body)
		}
	}
	rows := jsonOf(t, []any{f.state(), f.op(testOpID), f.steps(testOpID)})
	if strings.Contains(rows, adoptSecret) {
		t.Fatal("the env value reached DynamoDB")
	}
	if strings.Contains(jsonOf(t, res), adoptSecret) {
		t.Fatal("the env value is in the result")
	}
}

// Rule (L3): the case that blocks a deploy, drift (planner.DriftError), is closed
// by adopt and the next comparison finds nothing.
func TestAdoptClosesTheDriftThatBlockedTheDeploy(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	observed, _ := f.aws.observe(t.Context(), nil)
	var de *planner.DriftError
	if err := planner.CheckDrift(&f.base, observed); !errors.As(err, &de) || !errors.Is(err, planner.ErrDrift) {
		t.Fatalf("precondition: L3 must report drift, got %v", err)
	}
	if blocked := f.op(testOpID); blocked.Status != model.OpBlocked || blocked.BlockReason != model.BlockDrift {
		t.Fatalf("precondition: %+v", blocked)
	}
	if _, err := Adopt(t.Context(), f.deps, f.input(f.takeLease("exec-2"))); err != nil {
		t.Fatal(err)
	}
	doc, err := f.bl.Get(t.Context(), adoptSvc, adoptStage, baseline.Ref{URI: f.state().BaselineRef, SHA256: f.state().BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	if err := planner.CheckDrift(&doc.Snapshot, observed); err != nil {
		t.Fatalf("after adopt the next deploy must find no drift: %v", err)
	}
}

// Rule: FAILED is final and changed no traffic: nothing to adopt (contract-12).
func TestAdoptRefusesAFailedOperation(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	failed := model.Op{Key: model.Key{PK: testPK, SK: model.OpSK("op-failed")}, Kind: model.OpKindDeploy, Status: model.OpFailed,
		Phase: model.PhaseDone, Direction: model.DirectionForward, Revision: 2, BaseGeneration: adoptBaseGen,
		FailReason: model.FailVerifiedNotApplied, FailedStep: 1}
	if err := f.st.Do(t.Context(), store.Create(failed)); err != nil {
		t.Fatal(err)
	}
	lease := f.takeLease("exec-2")
	f.db.writes.Store(0)

	in := f.input(lease)
	in.OpID = "op-failed"
	if _, err := Adopt(t.Context(), f.deps, in); !errors.Is(err, ErrNotAdoptable) || !strings.Contains(err.Error(), "FAILED") {
		t.Fatalf("named FAILED op: %v", err)
	}
	// STATE that still names a FAILED op as active (never written by S5, but a
	// reader must not adopt it anyway).
	in = f.input(lease)
	if err := f.st.Do(t.Context(), store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, f.op(testOpID).Revision,
		[]store.Change{store.Set("status", model.OpFailed)})); err != nil {
		t.Fatal(err)
	}
	f.db.writes.Store(0)
	if _, err := Adopt(t.Context(), f.deps, in); !errors.Is(err, ErrNotAdoptable) || !strings.Contains(err.Error(), "FAILED") {
		t.Fatalf("active FAILED op: %v", err)
	}
	if f.db.writes.Load() != 0 || f.nextBaselineStored() {
		t.Fatal("something was written")
	}
}

// Rule: no lease, or a lease that is not the one in STATE (another owner, an
// older epoch, released), never adopts.
func TestAdoptRefusesWithoutOurLease(t *testing.T) {
	t.Parallel()
	t.Run("another owner took the lease", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		mine := f.takeLease("exec-2")
		f.clock.Advance(store.LeaseDuration + time.Second)
		other, err := store.NewOwner(4900, 1, "exec-9")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.TakeOver(t.Context(), testPK, other); err != nil {
			t.Fatal(err)
		}
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(mine)); !errors.Is(err, ErrAdoptLease) {
			t.Fatalf("err=%v", err)
		}
		f.untouchedBy(t, model.AvailabilityBlocked)
	})
	t.Run("released lease", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		mine := f.takeLease("exec-2")
		if err := mine.Release(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(mine)); !errors.Is(err, ErrAdoptLease) {
			t.Fatalf("err=%v", err)
		}
		f.untouchedBy(t, model.AvailabilityAvailable)
	})
}

// untouchedBy is untouched without asserting the baseline pointer (a released
// lease test changes availability).
func (f *adoptFixture) untouchedBy(t *testing.T, avail model.Availability) {
	t.Helper()
	if n := f.db.writes.Load(); n != 0 {
		t.Fatalf("%d DynamoDB writes", n)
	}
	if f.nextBaselineStored() {
		t.Fatal("a baseline of the next generation was written")
	}
	if s := f.state(); s.Generation != adoptBaseGen || s.Availability != avail {
		t.Fatalf("STATE %+v", s)
	}
}

// Rule: adopt starts from BLOCKED: a deploy that runs is not adopted, an
// interrupted onboarding is resumed, a mismatched generation is an integrity error.
func TestAdoptRefusesWhatIsNotBlocked(t *testing.T) {
	t.Parallel()
	t.Run("a deploy that is running", func(t *testing.T) {
		f := newAdoptFixture(t, false)
		owner := f.owner("exec-2")
		l, err := f.st.Acquire(t.Context(), testPK, owner, adoptBaseGen, testOpID)
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Transact(t.Context(), store.Create(model.Op{Key: model.Key{PK: testPK, SK: model.OpSK(testOpID)}, Kind: model.OpKindDeploy,
			Status: model.OpRunning, Direction: model.DirectionForward, Revision: 1, BaseGeneration: adoptBaseGen})); err != nil {
			t.Fatal(err)
		}
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrNotAdoptable) || !strings.Contains(err.Error(), "BLOCKED") {
			t.Fatalf("err=%v", err)
		}
		f.untouchedBy(t, model.AvailabilityBusy)
	})
	t.Run("interrupted onboarding has no OP row", func(t *testing.T) {
		f := newAdoptFixture(t, false)
		l, err := f.st.Acquire(t.Context(), testPK, f.owner("exec-2"), adoptBaseGen, "op-0")
		if err != nil {
			t.Fatal(err)
		}
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrNotAdoptable) || !strings.Contains(err.Error(), "resume") {
			t.Fatalf("err=%v", err)
		}
		f.untouchedBy(t, model.AvailabilityBusy)
	})
	t.Run("the operation was based on another generation", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		op := f.op(testOpID)
		if err := f.st.Do(t.Context(), store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, op.Revision,
			[]store.Change{store.Set("baseGeneration", int64(2))})); err != nil {
			t.Fatal(err)
		}
		l := f.takeLease("exec-2")
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptConflict) {
			t.Fatalf("err=%v", err)
		}
		f.untouchedBy(t, model.AvailabilityBlocked)
	})
}

// Rule: AWS is observed until it is stable (two equal photos, every function
// Active): the baseline is never a state in motion.
func TestAdoptObservesUntilAWSIsStable(t *testing.T) {
	t.Parallel()
	t.Run("waits while a function updates", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		f.aws.before = func(call int, s *model.Snapshot) {
			if call <= 2 {
				fn := s.Functions["api"]
				fn.LastUpdateStatus = "InProgress"
				s.Functions["api"] = fn
			}
		}
		if _, err := Adopt(t.Context(), f.deps, f.input(f.takeLease("exec-2"))); err != nil {
			t.Fatal(err)
		}
		if f.sleeps != 2 {
			t.Fatalf("slept %d times, want 2", f.sleeps)
		}
	})
	t.Run("gives up after the bounded tries", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		f.aws.before = func(_ int, s *model.Snapshot) {
			fn := s.Functions["api"]
			fn.State = "Pending"
			s.Functions["api"] = fn
		}
		l := f.takeLease("exec-2")
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptUnstable) {
			t.Fatalf("err=%v", err)
		}
		if f.aws.callCount() != adoptTries || f.sleeps != adoptTries-1 {
			t.Fatalf("observed %d times, slept %d", f.aws.callCount(), f.sleeps)
		}
		f.untouchedBy(t, model.AvailabilityBlocked)
	})
	t.Run("refuses a failed function at once", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		f.aws.before = func(_ int, s *model.Snapshot) {
			fn := s.Functions["api"]
			fn.LastUpdateStatus = "Failed"
			s.Functions["api"] = fn
		}
		l := f.takeLease("exec-2")
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptUnstable) || f.aws.callCount() != 1 {
			t.Fatalf("err=%v after %d observations", err, f.aws.callCount())
		}
		f.untouchedBy(t, model.AvailabilityBlocked)
	})
	t.Run("refuses a state that moves between two photos", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		f.aws.before = func(call int, s *model.Snapshot) {
			s.Functions["api"] = adoptFn("8", string(rune('a'+call)))
		}
		l := f.takeLease("exec-2")
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptUnstable) || !strings.Contains(err.Error(), "changed between") {
			t.Fatalf("err=%v", err)
		}
		f.untouchedBy(t, model.AvailabilityBlocked)
	})
	t.Run("an observation error writes nothing", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		boom := errors.New("lambda is down")
		f.aws.err = boom
		l := f.takeLease("exec-2")
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, boom) {
			t.Fatalf("err=%v", err)
		}
		f.untouchedBy(t, model.AvailabilityBlocked)
	})
}

// A function with no alias (what a deploy that failed after creating it leaves) is refused with the exact way out.
func TestAdoptRefusesAFunctionWithoutAliasAndSaysHowToRemoveIt(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	f.aws.before = func(_ int, s *model.Snapshot) {
		fn := s.Functions["api"]
		fn.AliasName, fn.AliasRouting = "", nil
		s.Functions["api"] = fn
	}
	l := f.takeLease("exec-2")
	f.db.writes.Store(0)
	_, err := Adopt(t.Context(), f.deps, f.input(l))
	if !errors.Is(err, ErrAdoptIncomplete) {
		t.Fatalf("err=%v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "aws lambda delete-function --function-name "+f.aws.snap.Functions["api"].Name) || !strings.Contains(msg, "no alias") {
		t.Fatalf("the error does not give the way out: %v", err)
	}
	f.untouchedBy(t, model.AvailabilityBlocked)
}

// Rule: the observation must be comparable by the next deploy (alias and the
// RevisionId of the published configuration); otherwise L3 would read "no drift"
// for ever.
func TestAdoptRefusesAnObservationThatCannotBeABaseline(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*model.FunctionSnapshot){
		"no alias":                func(f *model.FunctionSnapshot) { f.AliasName = "" },
		"alias serves nothing":    func(f *model.FunctionSnapshot) { f.AliasRouting = nil },
		"no published RevisionId": func(f *model.FunctionSnapshot) { f.Published.RevisionID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptFixture(t, true)
			f.aws.before = func(_ int, s *model.Snapshot) {
				fn := s.Functions["api"]
				mutate(&fn)
				s.Functions["api"] = fn
			}
			l := f.takeLease("exec-2")
			f.db.writes.Store(0)
			if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptIncomplete) {
				t.Fatalf("err=%v", err)
			}
			f.untouchedBy(t, model.AvailabilityBlocked)
		})
	}
}

// Rule: a function that is gone from AWS is gone from the baseline; one the
// blocked package created is observed (and recorded) even though the baseline does
// not know it.
func TestAdoptBaselineHoldsWhatExistsInAWS(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	f.deps.PackageFunctions = func(_ context.Context, ref string) ([]observe.Target, error) {
		if !strings.HasSuffix(ref, "/manifest.json") {
			t.Errorf("package ref %q", ref)
		}
		return []observe.Target{{Key: "worker", Name: "svc-dev-worker"}}, nil
	}
	f.aws.before = func(_ int, s *model.Snapshot) {
		w := adoptFn("3", "w")
		w.Name = "svc-dev-worker"
		s.Functions["worker"] = w
		s.Functions["ghost"] = model.FunctionSnapshot{Name: "svc-dev-ghost", Exists: false}
	}
	res, err := Adopt(t.Context(), f.deps, f.input(f.takeLease("exec-2")))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res.Functions, ","); got != "api,worker" {
		t.Fatalf("functions %q", got)
	}
	names := map[string]bool{}
	for _, tg := range f.aws.targets[0] {
		names[tg.Name] = true
	}
	if !names["svc-dev-api"] || !names["svc-dev-worker"] || len(names) != 2 {
		t.Fatalf("observed targets %v", f.aws.targets[0])
	}
}

// Rule: the baseline of the service is only a hint for WHICH functions to look at:
// when it cannot be read the adoption goes on from the package, and without
// either there is nothing to observe.
func TestAdoptWithAnUnreadableBaseline(t *testing.T) {
	t.Parallel()
	corrupt := func(f *adoptFixture, l *store.Lease) {
		if err := f.st.Do(f.t.Context(), store.UpdateState(testPK, l.Fence(),
			[]store.Change{store.Set("baselineSha256", strings.Repeat("0", 64))})); err != nil {
			f.t.Fatal(err)
		}
	}
	t.Run("the package gives the functions", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		l := f.takeLease("exec-2")
		corrupt(f, l)
		f.deps.PackageFunctions = func(context.Context, string) ([]observe.Target, error) {
			return []observe.Target{{Key: "api", Name: "svc-dev-api"}}, nil
		}
		res, err := Adopt(t.Context(), f.deps, f.input(l))
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "cannot be read") {
			t.Fatalf("warnings %v", res.Warnings)
		}
	})
	t.Run("nothing to observe", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		l := f.takeLease("exec-2")
		corrupt(f, l)
		f.db.writes.Store(0)
		if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptIncomplete) {
			t.Fatalf("err=%v", err)
		}
		if f.aws.callCount() != 0 || f.nextBaselineStored() {
			t.Fatal("AWS was observed or a baseline written")
		}
	})
}

// Rule: the baseline key is content-addressed. An orphan of the generation+1
// slot (written, close failed) blocks nothing: another content gets another key
// and closes, and the same content is the same key (stored once, a retry).
func TestAdoptBaselineIsContentAddressed(t *testing.T) {
	t.Parallel()
	t.Run("an orphan with another content does not block", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		orphan, err := f.bl.Put(t.Context(), adoptSvc, adoptStage, adoptBaseGen+1, adoptSnap("9", "z"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := Adopt(t.Context(), f.deps, f.input(f.takeLease("exec-2")))
		if err != nil {
			t.Fatal(err)
		}
		if res.Baseline.URI == orphan.URI || res.Baseline.SHA256 == orphan.SHA256 {
			t.Fatalf("the adopt reused the orphan: %+v vs %+v", res.Baseline, orphan)
		}
		if st := f.state(); st.Generation != adoptBaseGen+1 || st.BaselineRef != res.Baseline.URI || st.BaselineSHA256 != res.Baseline.SHA256 {
			t.Fatalf("STATE %+v does not hold the new baseline", st)
		}
		// The orphan is untouched garbage: never overwritten, never deleted.
		if n := len(f.s3.Versions(adoptBucket, baseline.Key(adoptSvc, adoptStage, adoptBaseGen+1, orphan.SHA256))); n != 1 {
			t.Fatalf("%d versions of the orphan", n)
		}
	})
	t.Run("same content: a retry", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		pre, err := f.bl.Put(t.Context(), adoptSvc, adoptStage, adoptBaseGen+1, adoptSnap("8", "1"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := Adopt(t.Context(), f.deps, f.input(f.takeLease("exec-2")))
		if err != nil {
			t.Fatal(err)
		}
		if res.Baseline.URI != pre.URI {
			t.Fatalf("same content must be the same key: %s vs %s", res.Baseline.URI, pre.URI)
		}
		if n := len(f.s3.Versions(adoptBucket, baseline.Key(adoptSvc, adoptStage, adoptBaseGen+1, res.Baseline.SHA256))); n != 1 {
			t.Fatalf("%d versions", n)
		}
	})
}

// Rule 2/4: the close is one transaction under the fence. A race that changes the
// OP between the read and the write applies nothing; a lost answer is recognised
// as our own write and is not an error.
func TestAdoptClosesInOneTransaction(t *testing.T) {
	t.Parallel()
	t.Run("a race applies nothing", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		l := f.takeLease("exec-2")
		d := f.deps
		d.Store = &hookTx{AdoptStore: f.st, hook: func() {
			op := f.op(testOpID)
			if err := f.st.Do(t.Context(), store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, op.Revision,
				[]store.Change{store.Set("phase", model.PhaseReconciling)})); err != nil {
				t.Error(err)
			}
		}}
		_, err := Adopt(t.Context(), d, f.input(l))
		if !errors.Is(err, ErrAdoptConflict) || !errors.Is(err, store.ErrTransactionCanceled) {
			t.Fatalf("err=%v", err)
		}
		st := f.state()
		if st.Generation != adoptBaseGen || st.Availability != model.AvailabilityBlocked || st.BaselineRef != f.baseRef.URI || st.LeaseOwner != l.Owner {
			t.Fatalf("STATE %+v", st)
		}
		if op := f.op(testOpID); op.Status != model.OpBlocked || op.AdoptActor != "" {
			t.Fatalf("OP %+v", op)
		}
		if n := len(f.steps(testOpID)); n != 1 {
			t.Fatalf("%d steps, want the seeded one", n)
		}
	})
	t.Run("a lost answer is our own write", func(t *testing.T) {
		f := newAdoptFixture(t, true)
		d := f.deps
		la := &lostAnswer{AdoptStore: f.st}
		d.Store = la
		res, err := Adopt(t.Context(), d, f.input(f.takeLease("exec-2")))
		if err != nil {
			t.Fatal(err)
		}
		if la.n.Load() != 2 || res.Generation != adoptBaseGen+1 {
			t.Fatalf("transactions %d, result %+v", la.n.Load(), res)
		}
		if op := f.op(testOpID); op.Status != model.OpAdopted || op.Revision != f.opRevisionAfterOneClose() {
			t.Fatalf("OP %+v", op)
		}
		if n := len(f.steps(testOpID)); n != 2 {
			t.Fatalf("%d steps, want the seeded one and one ADOPT", n)
		}
	})
}

// opRevisionAfterOneClose: the OP was created at revision 1 and the close bumped
// it exactly once (Block bumped it once before).
func (f *adoptFixture) opRevisionAfterOneClose() int64 { return 3 }
