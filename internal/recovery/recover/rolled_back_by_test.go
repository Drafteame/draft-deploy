package recover

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// The `rollback` command records who ran it, and when, in the operation it closes.
func TestRollbackRecordsWhoRanItAndWhen(t *testing.T) {
	f := blockedDeploy(t)
	in := f.input("exec-2")
	in.Actor = " carol "
	if _, err := Rollback(t.Context(), f.deps(), in); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	op := f.op()
	if op.Status != model.OpRolledBack || op.RolledBackBy != "carol" || op.ClosedAt <= 0 {
		t.Fatalf("op = status %s rolledBackBy %q closedAt %d", op.Status, op.RolledBackBy, op.ClosedAt)
	}
}

func TestRollbackWithoutActorRecordsNoRolledBackBy(t *testing.T) {
	f := blockedDeploy(t)
	if _, err := f.rollback("exec-2"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if op := f.op(); op.RolledBackBy != "" || op.ClosedAt <= 0 {
		t.Fatalf("op = rolledBackBy %q closedAt %d", op.RolledBackBy, op.ClosedAt)
	}
}

func TestRevertRecordsWhoRanIt(t *testing.T) {
	f := twoReleases(t)
	res, err := f.revert(func(in *RevertInput) { in.Actor = "dave" })
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	if op := f.revertOp(res.OpID); op.RolledBackBy != "dave" || op.ClosedAt <= 0 {
		t.Fatalf("op = rolledBackBy %q closedAt %d", op.RolledBackBy, op.ClosedAt)
	}
}

func TestRevertWithoutActorRecordsNoRolledBackBy(t *testing.T) {
	f := twoReleases(t)
	res, err := f.revert(nil)
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	if op := f.revertOp(res.OpID); op.RolledBackBy != "" {
		t.Fatalf("rolledBackBy = %q", op.RolledBackBy)
	}
}
