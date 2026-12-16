package triggers_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

func (e *env) undoer(en triggers.Runner) *triggers.Undoer {
	e.t.Helper()
	u, err := triggers.NewUndoer(en, e.aws, e.lease.Guard)
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

// syncedChanges runs a Sync that creates one mapping (queue) and updates another (otherQueue, seeded with batch size 25), and returns
// what the step recorded.
func syncedChanges(t *testing.T, e *env) []triggers.MappingChange {
	t.Helper()
	e.aws.seedMapping(otherQueue, 25)
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: []map[string]any{
		{"sqs": map[string]any{"arn": queue, "batchSize": 5}},
		{"sqs": map[string]any{"arn": otherQueue, "batchSize": 7}},
	}}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	for _, r := range e.ledger() {
		if r.Kind == model.StepSyncTriggers {
			if ms, ok := triggers.RecordedMappings(r.Result); ok {
				return ms
			}
		}
	}
	t.Fatal("the sync recorded no mappings")
	return nil
}

func (f *fakeAWS) mappingByArn(arn string) (state string, batch int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.mappings {
		if aws.ToString(m.EventSourceArn) == arn {
			return aws.ToString(m.State), aws.ToInt32(m.BatchSize)
		}
	}
	return "gone", 0
}

// A rollback disables the mapping the deploy created (without deleting it) and puts the batch size of the one it updated back.
func TestUndoDisablesWhatTheDeployCreatedAndRestoresWhatItUpdated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	changes := syncedChanges(t, e)
	if st, _ := e.aws.mappingByArn(queue); st == "Disabled" {
		t.Fatal("the created mapping was disabled by the sync itself")
	}
	res, err := e.undoer(e.engine()).Undo(t.Context(), triggers.UndoInput{Function: fn, Alias: "live", Mappings: changes})
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if st, _ := e.aws.mappingByArn(queue); st != "Disabled" {
		t.Fatalf("the created mapping is %q, want Disabled", st)
	}
	if e.aws.count("DeleteEventSourceMapping") != 0 {
		t.Fatal("undo deleted a mapping")
	}
	if _, batch := e.aws.mappingByArn(otherQueue); batch != 25 {
		t.Fatalf("batch size = %d, want the previous 25", batch)
	}
	// The row says what it was: mode undo, with the mappings, and no ARN.
	var row model.Step
	for _, r := range e.ledger() {
		if strings.Contains(r.Desired, `"mode":"undo"`) {
			row = r
		}
	}
	if _, ok := triggers.DesiredOf(row.Desired); !ok || strings.Contains(row.Desired, "arn:aws") {
		t.Fatalf("desired = %q", row.Desired)
	}
	// Running it again writes nothing: AWS already has it back.
	writes := e.aws.count("UpdateEventSourceMapping")
	if _, err := e.undoer(e.engine()).Undo(t.Context(), triggers.UndoInput{Function: fn, Alias: "live", Mappings: changes}); err != nil {
		t.Fatal(err)
	}
	if e.aws.count("UpdateEventSourceMapping") != writes {
		t.Fatal("a second undo wrote again")
	}
}

func TestUndoOfAMappingThatIsGoneIsDone(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	changes := syncedChanges(t, e)
	e.aws.mu.Lock()
	for id, m := range e.aws.mappings {
		if aws.ToString(m.EventSourceArn) == queue {
			delete(e.aws.mappings, id)
		}
	}
	e.aws.mu.Unlock()
	if _, err := e.undoer(e.engine()).Undo(t.Context(), triggers.UndoInput{Function: fn, Alias: "live", Mappings: changes}); err != nil {
		t.Fatal(err)
	}
}

// What cannot come back is said, never skipped silently.
func TestUnrestorableNamesWhatUndoCannotPutBack(t *testing.T) {
	t.Parallel()
	batch := int32(10)
	got := triggers.Unrestorable([]triggers.MappingChange{
		{UUID: "u1", Source: "sqs", Created: true},
		{UUID: "u2", Source: "sqs", PreviousBatchSize: &batch},
		{Source: "kinesis", Created: true},
	})
	text := strings.Join(got, "\n")
	for _, want := range []string{"mapping u2: it had no batching window", "mapping u2: it had no maximum concurrency", "a kinesis mapping the deploy created has no recorded id"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "u1") {
		t.Errorf("a created mapping is restorable (disabled), got:\n%s", text)
	}
	if _, ok := triggers.RecordedMappings(`{"mode":"apply","events":1}`); ok {
		t.Fatal("a result without a record reads as recorded")
	}
}

// A sync that created one mapping and then failed on the second (a queue that does not exist) records nothing in its
// SYNC_TRIGGERS row. Undo finds the mapping the operation tagged on AWS and disables it, without deleting it.
func TestUndoFindsTheMappingsOfAFailedApplyByTheOperationTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.failAfter = map[string]int{"CreateEventSourceMapping": 1}
	e.aws.failOn = map[string]error{"CreateEventSourceMapping": &smithy.GenericAPIError{Code: "InvalidParameterValueException"}}
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: []map[string]any{
		{"sqs": map[string]any{"arn": queue, "batchSize": 5}},
		{"sqs": map[string]any{"arn": otherQueue, "batchSize": 7}},
	}}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err == nil {
		t.Fatal("the sync did not fail on the second queue")
	}
	if st, _ := e.aws.mappingByArn(queue); st == "Disabled" {
		t.Fatal("the sync left the created mapping disabled before the undo")
	}
	for _, r := range e.ledger() {
		if r.Kind == model.StepSyncTriggers && r.Status == model.StepFailed && r.Result != "" {
			t.Fatalf("the failed row records %q, want nothing", r.Result)
		}
	}
	res, err := e.undoer(e.engine()).Undo(t.Context(), triggers.UndoInput{Function: fn, Alias: "live", OpID: opID})
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if st, _ := e.aws.mappingByArn(queue); st != "Disabled" {
		t.Fatalf("the mapping the failed apply created is %q, want Disabled", st)
	}
	if e.aws.count("DeleteEventSourceMapping") != 0 {
		t.Fatal("undo deleted a mapping")
	}
}
