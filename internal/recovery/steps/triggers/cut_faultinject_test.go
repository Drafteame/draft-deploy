//go:build faultinject

package triggers_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// Cutting at each of the four phases and resuming leaves the same triggers as an
// uncut deploy.
func TestCutMidwayAndResumeLeavesTheSameTriggersAsAnUncutDeploy(t *testing.T) {
	in := syncInput()
	ref := newEnv(t)
	if _, err := ref.steps(ref.engine()).Sync(t.Context(), in); err != nil {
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
			if _, err := e.steps(e.engine()).Sync(t.Context(), in); !errors.Is(err, faults.ErrCut) {
				t.Fatalf("err = %v, want the cut", err)
			}
			restore()
			if rows := e.ledger(); len(rows) != tc.wantRows {
				t.Fatalf("ledger = %+v", rows)
			}
			again := in
			if tc.wantRows == 1 {
				fresh := e.steps(e.engine())
				if _, err := fresh.Sync(t.Context(), in); !errors.Is(err, engine.ErrPreviousNotConfirmed) {
					t.Fatalf("next step = %v", err)
				}
				res, rerr := e.engine().Resolve(t.Context(), engine.ResolveSpec{Function: fn, Verify: fresh.VerifySync(in)})
				if res.Status != tc.wantResolve || (tc.wantResolve == model.StepConfirmed) != (rerr == nil) {
					t.Fatalf("resolve = %+v, %v; want %s", res, rerr, tc.wantResolve)
				}
				again.Retry = tc.wantResolve == model.StepFailed
			}
			if tc.wantResolve != model.StepConfirmed {
				if _, err := e.steps(e.engine()).Sync(t.Context(), again); err != nil {
					t.Fatalf("re-run: %v", err)
				}
			}
			if !reflect.DeepEqual(e.aws.ruleNames(), ref.aws.ruleNames()) || !reflect.DeepEqual(e.aws.mappingArns(), ref.aws.mappingArns()) || len(e.aws.statements) != len(ref.aws.statements) {
				t.Fatal("triggers after cut and resume differ from the uncut deploy")
			}
		})
	}
}
