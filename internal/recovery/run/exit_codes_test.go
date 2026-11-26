package run

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// 6 is reserved for rollback (ExitRollbackUnhealthy): distinct from every other
// code and never produced by the status mapping of a deploy.
func TestExitCodeSixIsReservedForRollbackAndNeverMapped(t *testing.T) {
	if ExitRollbackUnhealthy != 6 {
		t.Fatalf("ExitRollbackUnhealthy = %d, want 6", ExitRollbackUnhealthy)
	}
	seen := map[int]bool{}
	for _, c := range []int{ExitOK, ExitFailed, ExitBlocked, ExitNotDeployed, ExitInProgress, ExitBusy, ExitRollbackUnhealthy} {
		if seen[c] {
			t.Fatalf("exit code %d is defined twice", c)
		}
		seen[c] = true
	}
	for _, st := range []model.OpStatus{model.OpSucceeded, model.OpBlocked, model.OpRolledBack, model.OpAdopted, model.OpCancelled, model.OpFailed, model.OpPending, model.OpRunning, ""} {
		if ExitCodeOf(st) == ExitRollbackUnhealthy {
			t.Fatalf("ExitCodeOf(%q) returned the code reserved for rollback", st)
		}
	}
}
