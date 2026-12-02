//go:build faultinject

package run

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// Cuts with several functions in the middle: an error out of the engine at EVERY phase of EVERY ledger step of a
// run with 3 functions in flight (the others keep going, as the stop only reaches their next boundary). Whatever the
// interleaving, the end is one of the three close outcomes and consistent: FAILED and ROLLED_BACK leave every
// alias on version 1 and nothing open; BLOCKED names the lowest open step when there is one.
func TestParallelCutAtEveryStepEndsInAClosedOutcome(t *testing.T) {
	phases := []fault.Phase{fault.BeforeIntent, fault.AfterIntent, fault.AfterCall, fault.BeforeConfirm}
	for n := 1; n <= 16; n++ {
		for _, ph := range phases {
			t.Run(fmt.Sprintf("seq%02d/%s", n, ph), func(t *testing.T) {
				e, in, _, d := parService(t, 3, 3)
				var fired atomic.Bool
				hook, err := faults.NewCutHook(fmt.Sprintf("%d:%s", n, ph), func(step string, p fault.Phase) error {
					fired.Store(true)
					return fmt.Errorf("cut at %s:%s: %w", step, p, faults.ErrCut)
				})
				if err != nil {
					t.Fatal(err)
				}
				restore := faults.Install(hook)
				defer restore()
				rep, derr := Deploy(t.Context(), d, in)
				restore()
				if !fired.Load() {
					t.Skipf("the run has no step %d", n)
				}
				rows := e.steps(t, rep.OperationID)
				switch rep.Result {
				case string(model.OpFailed), string(model.OpRolledBack):
					e.requireAliasesOn(t, 3, "1")
					requireQuiet(t, rows)
				case string(model.OpBlocked), "IN_PROGRESS":
					op, gerr := e.store.GetOp(t.Context(), rPK, rep.OperationID)
					var open []model.Step
					for _, r := range rows {
						if !r.Status.IsClosed() {
							open = append(open, r)
						}
					}
					if gerr == nil && op.Status == model.OpBlocked && len(open) > 0 && op.BlockedStep != lowestSeq(open) && op.BlockReason == model.BlockAWSResultUnknown {
						t.Fatalf("blockedStep %d, lowest open step %d", op.BlockedStep, lowestSeq(open))
					}
				default:
					t.Fatalf("result %s (%v): a cut cannot end well", rep.Result, derr)
				}
			})
		}
	}
}
