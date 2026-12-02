package store

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func closedOp(id string, gen int64, status model.OpStatus) model.Op {
	op := testOp(id, 1, status)
	op.ClosedGeneration = gen
	return op
}

func opIDs(ops []model.Op) []string {
	var ids []string
	for _, o := range ops {
		ids = append(ids, o.SK)
	}
	return ids
}

func TestListOpsClosedAt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("no row, one row, two rows", func(t *testing.T) {
		t.Parallel()
		s, _, _ := newTestStore(t)
		mustDo(t, s, Create(closedOp("op-a", 2, model.OpRolledBack)))
		mustDo(t, s, Create(closedOp("op-b", 3, model.OpSucceeded)))
		mustDo(t, s, Create(testOp("op-open", 1, model.OpRunning))) // never closed: no closedGeneration

		if ops, err := s.ListOpsClosedAt(ctx, testPK, 9); err != nil || len(ops) != 0 {
			t.Fatalf("gen 9: %v, %v, want no rows", opIDs(ops), err)
		}
		ops, err := s.ListOpsClosedAt(ctx, testPK, 2)
		if err != nil || len(ops) != 1 || ops[0].SK != model.OpSK("op-a") || ops[0].ClosedGeneration != 2 || ops[0].Status != model.OpRolledBack {
			t.Fatalf("gen 2: %+v, %v, want only op-a", ops, err)
		}
		mustDo(t, s, Create(closedOp("op-c", 2, model.OpRolledBack)))
		ops, err = s.ListOpsClosedAt(ctx, testPK, 2)
		if err != nil || len(ops) != 2 {
			t.Fatalf("gen 2 with a twin: %v, %v, want 2 rows", opIDs(ops), err)
		}
	})

	t.Run("function and step rows are not returned and pagination follows every page", func(t *testing.T) {
		t.Parallel()
		s, _, _ := newTestStore(t)
		s.pageSize = 2
		// The matching OP sorts after many rows of other operations: it is not on the first page.
		for _, n := range []int64{1, 2, 3, 4, 5} {
			mustDo(t, s, Create(testStep("op-a", n, model.StepConfirmed)))
		}
		mustDo(t, s, Create(model.FunctionRow{Key: model.Key{PK: testPK, SK: model.FunctionSK("op-a", "api")}, Classification: model.ClassNoop}))
		mustDo(t, s, Create(closedOp("op-a", 4, model.OpSucceeded)))
		mustDo(t, s, Create(closedOp("op-z", 2, model.OpRolledBack)))

		ops, err := s.ListOpsClosedAt(ctx, testPK, 2)
		if err != nil || len(ops) != 1 || ops[0].SK != model.OpSK("op-z") {
			t.Fatalf("gen 2: %v, %v, want only op-z (found after several pages)", opIDs(ops), err)
		}
		ops, err = s.ListOpsClosedAt(ctx, testPK, 4)
		if err != nil || len(ops) != 1 || ops[0].SK != model.OpSK("op-a") {
			t.Fatalf("gen 4: %v, %v, want only op-a, not its steps or function rows", opIDs(ops), err)
		}
	})

	t.Run("generation below 1 is invalid and reads nothing", func(t *testing.T) {
		t.Parallel()
		s, _, g := newTestStore(t)
		before := g.Calls()
		for _, gen := range []int64{0, -1} {
			if _, err := s.ListOpsClosedAt(ctx, testPK, gen); !errors.Is(err, ErrInvalidInput) {
				t.Errorf("gen %d: err = %v, want ErrInvalidInput", gen, err)
			}
		}
		if g.Calls() != before {
			t.Error("an invalid generation reached DynamoDB")
		}
	})

	t.Run("another partition is not read", func(t *testing.T) {
		t.Parallel()
		s, _, _ := newTestStore(t)
		other := closedOp("op-o", 2, model.OpRolledBack)
		other.PK = model.PartitionKey("123456789012", "us-east-1", "other", "dev")
		mustDo(t, s, Create(other))
		if ops, err := s.ListOpsClosedAt(ctx, testPK, 2); err != nil || len(ops) != 0 {
			t.Fatalf("%v, %v, want no rows", opIDs(ops), err)
		}
	})
}

func TestListOpsByReleaseSHA(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _, _ := newTestStore(t)
	s.pageSize = 2
	withSHA := func(id string, status model.OpStatus, sha string) model.Op {
		op := closedOp(id, 2, status)
		op.ReleaseSHA = sha
		return op
	}
	mustDo(t, s, Create(withSHA("op-a", model.OpSucceeded, "aaaa")))
	mustDo(t, s, Create(withSHA("op-b", model.OpBlocked, "aaaa")))
	mustDo(t, s, Create(withSHA("op-c", model.OpSucceeded, "bbbb")))
	mustDo(t, s, Create(testOp("op-none", 1, model.OpRunning))) // no commit recorded
	mustDo(t, s, Create(testStep("op-a", 1, model.StepConfirmed)))
	ops, err := s.ListOpsByReleaseSHA(ctx, testPK, "aaaa")
	if err != nil || len(ops) != 2 {
		t.Fatalf("aaaa: %v, %v, want op-a and op-b (any status; the caller picks)", opIDs(ops), err)
	}
	if ops, err := s.ListOpsByReleaseSHA(ctx, testPK, "cccc"); err != nil || len(ops) != 0 {
		t.Fatalf("cccc: %v, %v, want none", opIDs(ops), err)
	}
	if _, err := s.ListOpsByReleaseSHA(ctx, testPK, ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty sha: %v, want ErrInvalidInput", err)
	}
}
