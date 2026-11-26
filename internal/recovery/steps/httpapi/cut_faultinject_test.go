//go:build faultinject

package httpapi_test

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// Cutting the process at each of the four phases and resuming leaves the API as
// a deploy without cuts does: same definition, same deployment serving, mapping
// and permission in place, manual stage.
func TestCutMidwayAndResumeLeavesTheSameAPIAsAnUncutDeploy(t *testing.T) {
	in := newInput(true)

	ref := newEnv(t)
	if _, err := ref.steps(ref.engine()).Reconcile(t.Context(), in); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		phase       fault.Phase
		wantRows    int
		wantResolve model.StepStatus
	}{
		{fault.BeforeIntent, 0, ""},
		{fault.AfterIntent, 1, model.StepFailed},
		{fault.AfterCall, 1, model.StepConfirmed},
		{fault.BeforeConfirm, 1, model.StepConfirmed},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			e := newEnv(t)
			h, err := faults.NewCutHook("1:"+string(tc.phase), nil)
			if err != nil {
				t.Fatal(err)
			}
			restore := faults.Install(h)
			t.Cleanup(restore)
			if _, err := e.steps(e.engine()).Reconcile(t.Context(), in); !errors.Is(err, faults.ErrCut) {
				t.Fatalf("err = %v, want the cut", err)
			}
			restore() // the old process died

			if rows := e.ledger(); len(rows) != tc.wantRows {
				t.Fatalf("ledger = %+v", rows)
			}
			again := in
			if tc.wantRows == 1 {
				fresh := e.steps(e.engine())
				if _, err := fresh.Reconcile(t.Context(), in); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
					t.Fatalf("next step = %v, want it blocked by the INTENT", err)
				}
				prev, recorded, err := fresh.PreviousDeployment(t.Context(), opID)
				if err != nil || !recorded || prev != "d-0" {
					t.Fatalf("previous = %q, %v, %v", prev, recorded, err)
				}
				res, rerr := e.engine().Resolve(t.Context(), engine.ResolveSpec{Verify: fresh.VerifyReconcile(in.Desired, prev)})
				if res.Status != tc.wantResolve || (tc.wantResolve == model.StepConfirmed) != (rerr == nil) {
					t.Fatalf("resolve = %+v, %v; want %s", res, rerr, tc.wantResolve)
				}
				again.Retry = tc.wantResolve == model.StepFailed
			}
			if tc.wantResolve != model.StepConfirmed {
				if _, err := e.steps(e.engine()).Reconcile(t.Context(), again); err != nil {
					t.Fatalf("re-run: %v", err)
				}
			}
			if e.gw.activeDeployment() != ref.gw.activeDeployment() || e.gw.definition != ref.gw.definition ||
				e.gw.autoDeploy != ref.gw.autoDeploy || len(e.gw.mappings) != len(ref.gw.mappings) || e.perms.count() != ref.perms.count() {
				t.Fatalf("API after cut and resume: active %s def %q auto %v maps %d perms %d; uncut: active %s def %q auto %v maps %d perms %d",
					e.gw.activeDeployment(), e.gw.definition, e.gw.autoDeploy, len(e.gw.mappings), e.perms.count(),
					ref.gw.activeDeployment(), ref.gw.definition, ref.gw.autoDeploy, len(ref.gw.mappings), ref.perms.count())
			}
			// The rollback still has the right "before".
			if _, err := e.steps(e.engine()).RestoreStage(t.Context(), httpapiRestore(in)); err != nil {
				t.Fatalf("restore: %v", err)
			}
			if got := e.gw.activeDeployment(); got != "d-0" {
				t.Fatalf("after the rollback the stage serves %s", got)
			}
		})
	}
}
