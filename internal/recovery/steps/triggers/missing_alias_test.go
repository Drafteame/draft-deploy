package triggers_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

// A function adopted from Serverless has versions, no alias yet, and its SQS mapping is still attached to the unqualified
// function. The sync (after onboard created the alias) must move that mapping to the alias, not create a second one.
func TestMissingAliasMovesTheUnqualifiedMappingToTheAlias(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMappingOn(fn, queue, 5)
	res, err := e.steps(e.engine()).Sync(t.Context(), syncInput())
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if e.aws.count("CreateEventSourceMapping") != 0 || e.aws.count("UpdateEventSourceMapping") != 1 {
		t.Fatalf("create %d update %d: the mapping must be moved, not duplicated", e.aws.count("CreateEventSourceMapping"), e.aws.count("UpdateEventSourceMapping"))
	}
	if got := aws.ToString(e.aws.updated[0].FunctionName); got != fn+":live" {
		t.Fatalf("update targets %q, want the alias", got)
	}
	if len(e.aws.mappings) != 1 {
		t.Fatalf("mappings = %d, want 1", len(e.aws.mappings))
	}
	for _, m := range e.aws.mappings {
		if aws.ToString(m.FunctionArn) != fn+":live" {
			t.Fatalf("mapping still attached to %q", aws.ToString(m.FunctionArn))
		}
	}
	rows := e.ledger()
	changes, recorded := triggers.RecordedMappings(rows[0].Result)
	if !recorded || len(changes) != 1 || !changes[0].Moved || changes[0].PreviousFunction != fn {
		t.Fatalf("recorded = %+v (%v): the move must be in the result", changes, recorded)
	}
}

// The rollback of that sync puts the mapping back on the unqualified function.
func TestUndoOfAMovedMappingPutsItBackOnTheUnqualifiedFunction(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMappingOn(fn, queue, 5)
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	changes, _ := triggers.RecordedMappings(e.ledger()[0].Result)
	u, err := triggers.NewUndoer(e.engine(), e.aws, e.lease.Guard)
	if err != nil {
		t.Fatal(err)
	}
	in := triggers.UndoInput{Function: fn, Alias: "live", OpID: opID, Mappings: changes}
	if _, err := u.Undo(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	for _, m := range e.aws.mappings {
		if aws.ToString(m.FunctionArn) != fn {
			t.Fatalf("after undo the mapping is attached to %q, want %q", aws.ToString(m.FunctionArn), fn)
		}
	}
	if ok, _, err := u.VerifyUndo(in)(t.Context()); !ok || err != nil {
		t.Fatalf("verify after undo: %v, %v", ok, err)
	}
}
