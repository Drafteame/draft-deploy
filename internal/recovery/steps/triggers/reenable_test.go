package triggers_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

func (f *fakeAWS) setState(arn, state string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, m := range f.mappings {
		if aws.ToString(m.EventSourceArn) == arn {
			m.State = aws.String(state)
			return id
		}
	}
	return ""
}

func (f *fakeAWS) stateOf(arn string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.mappings {
		if aws.ToString(m.EventSourceArn) == arn {
			return aws.ToString(m.State)
		}
	}
	return ""
}

func syncOf(arns ...string) triggers.SyncInput {
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN}
	for _, a := range arns {
		in.Events = append(in.Events, map[string]any{"sqs": map[string]any{"arn": a, "batchSize": 5}})
	}
	return in
}

func lastSyncChanges(t *testing.T, e *env) []triggers.MappingChange {
	t.Helper()
	var out []triggers.MappingChange
	for _, r := range e.ledger() {
		if r.Kind != model.StepSyncTriggers {
			continue
		}
		var res struct {
			Mappings []triggers.MappingChange `json:"mappings"`
		}
		if json.Unmarshal([]byte(r.Result), &res) == nil && res.Mappings != nil {
			out = res.Mappings
		}
	}
	return out
}

// A rollback disabled the mapping draft-deploy had created. The deploy that brings the same events back enables it again: it
// would otherwise sit disabled and the queue would not be consumed.
func TestSyncEnablesAgainAMappingDraftDeployOwnsThatWasDisabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedOwnedMapping(queue, 5)
	e.aws.setState(queue, "Disabled")

	if _, err := e.steps(e.engine()).Sync(t.Context(), syncOf(queue)); err != nil {
		t.Fatal(err)
	}

	if got := e.aws.stateOf(queue); got != "Enabled" {
		t.Fatalf("state = %q, want Enabled", got)
	}
	ch := lastSyncChanges(t, e)
	if len(ch) != 1 || !ch[0].Reenabled || ch[0].Created {
		t.Fatalf("changes = %+v, want one re-enabled mapping", ch)
	}
}

// A mapping nobody owns that is disabled stays as it is (somebody disabled it on purpose), with a warning.
func TestSyncLeavesADisabledMappingWithoutTheOwnerTagDisabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(queue, 5)
	e.aws.setState(queue, "Disabled")
	in := syncOf(queue)
	warns := collect(&in)

	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}

	if got := e.aws.stateOf(queue); got != "Disabled" {
		t.Fatalf("state = %q, want Disabled", got)
	}
	if !hasWarning(*warns, "stays so") {
		t.Fatalf("warnings %q", *warns)
	}
}

// Verify does not call a sync applied while an owned mapping is disabled.
func TestVerifySyncRejectsAnOwnedMappingThatIsDisabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedOwnedMapping(queue, 5)
	e.aws.setState(queue, "Disabled")

	ok, _, err := e.steps(e.engine()).VerifySync(syncOf(queue))(t.Context())
	if err != nil || ok {
		t.Fatalf("verify = %v, %v; want not applied", ok, err)
	}
	e.aws.setState(queue, "Enabled")
	if ok, _, err := e.steps(e.engine()).VerifySync(syncOf(queue))(t.Context()); err != nil || !ok {
		t.Fatalf("verify of an enabled mapping = %v, %v", ok, err)
	}
}

// Rolling back the deploy that re-enabled a mapping disables it again.
func TestUndoDisablesAgainAMappingTheSyncReenabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedOwnedMapping(queue, 5)
	id := e.aws.setState(queue, "Disabled")
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncOf(queue)); err != nil {
		t.Fatal(err)
	}
	changes := lastSyncChanges(t, e)

	if _, err := e.undoer(e.engine()).Undo(t.Context(), triggers.UndoInput{Function: fn, Alias: "live", Mappings: changes}); err != nil {
		t.Fatal(err)
	}

	if got := e.aws.stateOf(queue); got != "Disabled" {
		t.Fatalf("mapping %s state = %q after the undo, want Disabled", id, got)
	}
}

// The first attempt of an apply created the first mapping and failed on the second. The retry finds the first one and records
// it as CREATED, so a rollback disables it (it did not exist before this operation).
func TestRetryOfAFailedApplyRecordsTheMappingItsFirstAttemptCreatedAsCreated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.failAfter = map[string]int{"CreateEventSourceMapping": 1}
	e.aws.failOn = map[string]error{"CreateEventSourceMapping": &smithy.GenericAPIError{Code: "ServiceException"}}
	in := syncOf(queue, otherQueue)
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err == nil {
		t.Fatal("the first attempt must fail")
	}

	// As in production: resume retries the FAILED row through the engine (AfterFailed); SyncInput.Retry is never set.
	if _, err := e.steps(afterFailed{e.engine()}).Sync(t.Context(), in); err != nil {
		t.Fatalf("retry: %v", err)
	}

	ch := lastSyncChanges(t, e)
	if len(ch) != 2 || !ch[0].Created || !ch[1].Created {
		t.Fatalf("changes = %+v, want both mappings recorded as created", ch)
	}
}

// afterFailed is how resume retries a FAILED row: the engine is told, the step is not.
type afterFailed struct{ *engine.Engine }

func (a afterFailed) Run(ctx context.Context, spec engine.Spec) (engine.Result, error) {
	spec.AfterFailed = true
	return a.Engine.Run(ctx, spec)
}

// A mapping an earlier deploy created (another operation) is an update on the retry, not a creation.
func TestRetryDoesNotRecordAnEarlierDeploysMappingAsCreated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedOwnedMapping(queue, 10) // owner tag, but no operation tag: an earlier deploy made it
	e.aws.failOn = map[string]error{"UpdateEventSourceMapping": &smithy.GenericAPIError{Code: "ServiceException"}}
	in := syncOf(queue)
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err == nil {
		t.Fatal("the first attempt must fail")
	}

	if _, err := e.steps(afterFailed{e.engine()}).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}

	ch := lastSyncChanges(t, e)
	if len(ch) != 1 || ch[0].Created || ch[0].PreviousBatchSize == nil || *ch[0].PreviousBatchSize != 10 {
		t.Fatalf("changes = %+v, want an update with the previous batch", ch)
	}
}

// A cut during the undo, before the call that disables the mapping again: verify must not call the undo done.
func TestVerifyUndoRejectsAReenabledMappingThatIsStillEnabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedOwnedMapping(queue, 5)
	e.aws.setState(queue, "Disabled")
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncOf(queue)); err != nil {
		t.Fatal(err)
	}
	in := triggers.UndoInput{Function: fn, Alias: "live", Mappings: lastSyncChanges(t, e)}

	ok, _, err := e.undoer(e.engine()).VerifyUndo(in)(t.Context())
	if err != nil || ok {
		t.Fatalf("verify with the mapping still enabled = %v, %v; want not done", ok, err)
	}
	e.aws.setState(queue, "Disabled")
	if ok, _, err := e.undoer(e.engine()).VerifyUndo(in)(t.Context()); err != nil || !ok {
		t.Fatalf("verify with the mapping disabled = %v, %v", ok, err)
	}
}
