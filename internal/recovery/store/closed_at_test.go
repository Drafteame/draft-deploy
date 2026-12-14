package store

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

var closedAtTestTime = time.Date(2026, 12, 14, 10, 30, 0, 0, time.UTC)

func TestCloseWritesClosedAt(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := closeInput(model.DirectionForward)
	in.ClosedAt = closedAtTestTime
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("Close: %v", err)
	}
	got := readCloseRows(t, s)
	assertClosed(t, got, model.OpSucceeded)
	if got.Op.ClosedAt != closedAtTestTime.UnixMilli() {
		t.Fatalf("closedAt = %d, want %d", got.Op.ClosedAt, closedAtTestTime.UnixMilli())
	}
	// A retry after a lost response carries the same value and is recognised as ours.
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("retry = %v, want idempotent success", err)
	}
}

func TestCloseWithoutClosedAtWritesNone(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	if err := s.Close(t.Context(), closeInput(model.DirectionForward)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := readCloseRows(t, s).Op.ClosedAt; got != 0 {
		t.Fatalf("closedAt = %d, want none", got)
	}
}

func TestCloseOwnsClosedAt(t *testing.T) {
	t.Parallel()
	in := closeInput(model.DirectionForward)
	in.OpChanges = []Change{Set("closedAt", int64(1))}
	if _, err := CloseWrites(in); err == nil {
		t.Fatal("OpChanges must not touch closedAt")
	}
}

// An OP row written before branch, trigger and closedAt existed decodes with them empty, and an empty value writes no attribute.
func TestOpWithoutBranchSourceClosedAtIsCompatible(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	old := model.Op{Key: model.Key{PK: testPK, SK: model.OpSK("op-old")}, Kind: model.OpKindDeploy, Status: model.OpSucceeded, Direction: model.DirectionForward, Revision: 1, ClosedGeneration: 2}
	mustDo(t, s, Create(old))
	got := mustGetOp(t, s, "op-old")
	if got.Branch != "" || got.Trigger != "" || got.ClosedAt != 0 || got.Actor != "" {
		t.Fatalf("old row = %+v", got)
	}
	item, err := attributevalue.MarshalMap(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, attr := range []string{"branch", "trigger", "closedAt", "actor"} {
		if _, ok := item[attr]; ok {
			t.Errorf("empty %s wrote an attribute", attr)
		}
	}

	full := old
	full.SK, full.Actor, full.Branch, full.Trigger, full.ClosedAt = model.OpSK("op-new"), "octocat", "feat/x", "merge", closedAtTestTime.UnixMilli()
	mustDo(t, s, Create(full))
	if got := mustGetOp(t, s, "op-new"); got.Actor != "octocat" || got.Branch != "feat/x" || got.Trigger != "merge" || got.ClosedAt != full.ClosedAt {
		t.Fatalf("new row = %+v", got)
	}
}
