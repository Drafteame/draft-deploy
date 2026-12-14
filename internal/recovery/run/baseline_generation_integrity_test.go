package run

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// pointStateAtBaselineOf rewrites STATE (under its own fence) so that it is closed at stateGen and
// points at a valid baseline document (right service/stage, matching hash) of docGen.
func (e *env) pointStateAtBaselineOf(t *testing.T, docGen, stateGen int64) {
	t.Helper()
	ctx := t.Context()
	st := e.state(t)
	doc, err := e.bl.Get(ctx, rService, rStage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := e.bl.Put(ctx, rService, rStage, docGen, doc.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	w := store.UpdateState(rPK, store.Fence{Owner: st.LeaseOwner, Epoch: st.LeaseEpoch}, []store.Change{
		store.Set("generation", stateGen), store.Set("baselineRef", ref.URI), store.Set("baselineSha256", ref.SHA256),
	})
	if err := e.store.Do(ctx, w); err != nil {
		t.Fatal(err)
	}
}

// The integrity check Doc.Generation == STATE.generation (session.go plan) in BOTH directions: a baseline
// of an older and of a newer generation than STATE blocks the deploy with CHECK_FAILED / ErrIntegrity, with
// no Lambda mutation and STATE not advanced.
func TestRunBlocksOnABaselineOfAnotherGenerationInBothDirections(t *testing.T) {
	for _, tc := range []struct {
		name         string
		doc, stateAt int64
	}{{"older baseline", 2, 3}, {"newer baseline", 4, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			e.pointStateAtBaselineOf(t, tc.doc, tc.stateAt)
			before, stBefore := e.mutations(), e.state(t)
			h := e.uploadPkg(i64(tc.stateAt), pkgFn{key: "a", code: "code-a2"})
			_, err := Run(t.Context(), e.deps(), e.input(h, "x1"))
			var be *BlockedError
			if !errors.As(err, &be) || be.Reason != model.BlockCheckFailed || !errors.Is(err, baseline.ErrIntegrity) {
				t.Fatalf("err = %v, want BLOCKED CHECK_FAILED wrapping ErrIntegrity", err)
			}
			if n := e.mutations(); n != before {
				t.Fatalf("%d Lambda mutations, want none", n-before)
			}
			st := e.state(t)
			if st.Generation != stBefore.Generation || st.BaselineRef != stBefore.BaselineRef || st.Availability != model.AvailabilityBlocked {
				t.Fatalf("state = %+v, want blocked at generation %d on the same baseline", st, stBefore.Generation)
			}
		})
	}
}

// The same check in resume_plan.go: a blocked operation whose STATE points at a baseline of another
// generation is not resumed (CHECK_FAILED / ErrIntegrity), with no Lambda mutation and STATE not advanced.
func TestResumeBlocksOnABaselineOfAnotherGenerationInBothDirections(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  int64
	}{{"older baseline", 2}, {"newer baseline", 4}} {
		t.Run(tc.name, func(t *testing.T) {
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
			e.pointStateAtBaselineOf(t, tc.doc, 3)
			before, stBefore := e.mutations(), e.state(t)

			in, _ := e.resumeInput(t, h)
			_, err := Resume(t.Context(), e.execDeps(), in)
			var be *BlockedError
			if !errors.As(err, &be) || be.Reason != model.BlockCheckFailed || !errors.Is(err, baseline.ErrIntegrity) {
				t.Fatalf("err = %v, want BLOCKED CHECK_FAILED wrapping ErrIntegrity", err)
			}
			if n := e.mutations(); n != before {
				t.Fatalf("%d Lambda mutations, want none", n-before)
			}
			st := e.state(t)
			if st.Generation != stBefore.Generation || st.BaselineRef != stBefore.BaselineRef || st.ActiveOperationID != res.OpID || st.Availability != model.AvailabilityBlocked {
				t.Fatalf("state = %+v, want blocked, same generation, same baseline, same operation", st)
			}
		})
	}
}
