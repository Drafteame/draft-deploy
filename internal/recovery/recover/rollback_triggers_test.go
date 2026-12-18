package recover

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// rbMappings is the Lambda side of the triggers a rollback undoes: mappings by UUID.
type rbMappings struct {
	mu      sync.Mutex
	byID    map[string]*lambdatypes.EventSourceMappingConfiguration
	updates []*lambda.UpdateEventSourceMappingInput
	// tags by mapping ARN, as Lambda keeps them.
	tags map[string]map[string]string
}

func newRBMappings(ms ...*lambdatypes.EventSourceMappingConfiguration) *rbMappings {
	m := &rbMappings{byID: map[string]*lambdatypes.EventSourceMappingConfiguration{}, tags: map[string]map[string]string{}}
	for _, x := range ms {
		m.byID[aws.ToString(x.UUID)] = x
	}
	return m
}

func (m *rbMappings) ListEventSourceMappings(_ context.Context, _ *lambda.ListEventSourceMappingsInput, _ ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := &lambda.ListEventSourceMappingsOutput{}
	for _, x := range m.byID {
		out.EventSourceMappings = append(out.EventSourceMappings, *x)
	}
	return out, nil
}

func (m *rbMappings) ListTags(_ context.Context, in *lambda.ListTagsInput, _ ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &lambda.ListTagsOutput{Tags: m.tags[aws.ToString(in.Resource)]}, nil
}

func (m *rbMappings) UpdateEventSourceMapping(_ context.Context, in *lambda.UpdateEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updates = append(m.updates, in)
	x := m.byID[aws.ToString(in.UUID)]
	if in.Enabled != nil {
		x.State = aws.String(map[bool]string{true: "Enabled", false: "Disabled"}[*in.Enabled])
	}
	if in.BatchSize != nil {
		x.BatchSize = in.BatchSize
	}
	if in.FunctionName != nil {
		x.FunctionArn = aws.String(lambdaARN(aws.ToString(in.FunctionName)))
	}
	return &lambda.UpdateEventSourceMappingOutput{}, nil
}

// syncWithResult writes a confirmed SYNC_TRIGGERS apply row with the given result.
func (f *rbFx) syncWithResult(function, result string) {
	f.t.Helper()
	f.seq++
	row := model.Step{Key: model.Key{PK: rbPK, SK: model.StepSK(rbOp, f.seq)}, Kind: model.StepSyncTriggers, Status: model.StepConfirmed, Function: function,
		Desired: rbDesired(map[string]any{"mode": "apply", "function": function}), Result: result, LeaseEpoch: 1}
	if err := f.old.Transact(f.t.Context(), store.Create(row)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *rbFx) rollbackWithTriggers(m *rbMappings) (RollbackResult, error) {
	d := f.deps()
	d.Clients.Triggers = m
	return Rollback(f.t.Context(), d, f.input("exec-2"))
}

func rbTriggerFixture(t *testing.T, result string) *rbFx {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	f.syncWithResult(rbName("a"), result)
	f.block()
	return f
}

const rbRecorded = `{"events":2,"mappings":[{"uuid":"new-1","source":"sqs","created":true},{"uuid":"old-1","source":"sqs","previousBatchSize":10,"previousMaximumBatchingWindow":0,"previousMaximumConcurrency":5}],"mode":"apply"}`

func rbMapping(id string, batch int32) *lambdatypes.EventSourceMappingConfiguration {
	return &lambdatypes.EventSourceMappingConfiguration{UUID: aws.String(id), BatchSize: aws.Int32(batch), State: aws.String("Enabled")}
}

// The deploy created one mapping and changed the batch of another: rollback disables the first, restores the second and
// records both as one confirmed SYNC_TRIGGERS undo step.
func TestRollbackUndoesTheMappingsTheDeployCreatedAndChanged(t *testing.T) {
	f := rbTriggerFixture(t, rbRecorded)
	m := newRBMappings(rbMapping("new-1", 10), rbMapping("old-1", 5))

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if got := aws.ToString(m.byID["new-1"].State); got != "Disabled" {
		t.Fatalf("the created mapping is %s, want Disabled", got)
	}
	if got := aws.ToInt32(m.byID["old-1"].BatchSize); got != 10 {
		t.Fatalf("batch of the changed mapping = %d, want the previous 10", got)
	}
	undo := 0
	for _, s := range f.steps() {
		if s.Kind == model.StepSyncTriggers && strings.Contains(s.Desired, `"mode":"undo"`) && s.Status == model.StepConfirmed {
			undo++
		}
	}
	if undo != 1 {
		t.Fatalf("%d confirmed undo step(s), want 1", undo)
	}
	if !containsAny(res.Warnings, "disabled, not deleted") {
		t.Fatalf("warnings %v do not say mappings are disabled, not deleted", res.Warnings)
	}
}

// A second rollback pass (a cut run resumed) makes no call: the undo is already confirmed.
func TestRollbackUndoOfTriggersIsIdempotentAcrossPasses(t *testing.T) {
	f := rbTriggerFixture(t, rbRecorded)
	m := newRBMappings(rbMapping("new-1", 10), rbMapping("old-1", 5))
	if _, err := f.rollbackWithTriggers(m); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	calls := len(m.updates)
	d := f.deps()
	d.Clients.Triggers = m
	_, _ = Rollback(f.t.Context(), d, f.input("exec-3"))
	if len(m.updates) != calls {
		t.Fatalf("a second pass made %d more update(s)", len(m.updates)-calls)
	}
}

// What cannot be restored is named: the previous mapping had no batching window nor concurrency to put back.
func TestRollbackSaysWhatTheTriggerUndoCannotRestore(t *testing.T) {
	f := rbTriggerFixture(t, `{"events":1,"mappings":[{"uuid":"old-1","source":"sqs","previousBatchSize":10}],"mode":"apply"}`)
	m := newRBMappings(rbMapping("old-1", 5))

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if !containsAny(res.Warnings, "had no batching window") || !containsAny(res.Warnings, "had no maximum concurrency") {
		t.Fatalf("warnings %v do not name what stays", res.Warnings)
	}
}

// A sync that changed nothing leaves nothing to undo and no "not recorded" warning.
func TestRollbackOfASyncThatChangedNothingMakesNoTriggerCall(t *testing.T) {
	f := rbTriggerFixture(t, `{"events":1,"mappings":[],"mode":"apply"}`)
	m := newRBMappings()

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if len(m.updates) != 0 {
		t.Fatalf("%d update(s) for a sync that changed nothing", len(m.updates))
	}
	if containsAny(res.Warnings, "does not record") {
		t.Fatalf("warnings %v claim the ledger lacks a record", res.Warnings)
	}
}

// An older release wrote no record: nothing is undone and the warning says why.
func TestRollbackWithoutARecordOfTheMappingsSaysItDidNotUndoThem(t *testing.T) {
	f := rbTriggerFixture(t, `{"events":1,"mode":"apply"}`)
	m := newRBMappings(rbMapping("x", 5))

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if len(m.updates) != 0 || !containsAny(res.Warnings, "does not record which event source mappings") {
		t.Fatalf("updates %d, warnings %v", len(m.updates), res.Warnings)
	}
}

// syncRow writes a SYNC_TRIGGERS apply row of the given status, with the alias and the result the deploy wrote.
func (f *rbFx) syncRow(function string, status model.StepStatus, result string) {
	f.t.Helper()
	f.seq++
	row := model.Step{Key: model.Key{PK: rbPK, SK: model.StepSK(rbOp, f.seq)}, Kind: model.StepSyncTriggers, Status: status, Function: function,
		Desired: rbDesired(map[string]any{"mode": "apply", "function": function, "alias": "live"}), Result: result, LeaseEpoch: 1}
	if err := f.old.Transact(f.t.Context(), store.Create(row)); err != nil {
		f.t.Fatal(err)
	}
}

// The deploy's SYNC_TRIGGERS failed after it created one mapping: its row records nothing. Rollback finds the mapping the
// operation tagged and disables it, leaves the untagged mapping alone, and says the failed step's effects were not all known.
func TestRollbackFindsTaggedMappingsOfAFailedSyncAndSaysWhatItCannotRestore(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	f.syncRow(rbName("a"), model.StepFailed, "")
	f.block()
	created := rbMapping("tagged-1", 10)
	created.EventSourceMappingArn = aws.String("arn:aws:lambda:us-east-1:123456789012:event-source-mapping:tagged-1")
	untagged := rbMapping("untagged-1", 10)
	untagged.EventSourceMappingArn = aws.String("arn:aws:lambda:us-east-1:123456789012:event-source-mapping:untagged-1")
	m := newRBMappings(created, untagged)
	m.tags[aws.ToString(created.EventSourceMappingArn)] = map[string]string{triggers.OwnerTagKey: triggers.OwnerTagValue, triggers.OpTagKey: rbOp}
	m.tags[aws.ToString(untagged.EventSourceMappingArn)] = map[string]string{triggers.OwnerTagKey: triggers.OwnerTagValue, triggers.OpTagKey: "op-other"}

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if got := aws.ToString(m.byID["tagged-1"].State); got != "Disabled" {
		t.Fatalf("the mapping the operation created is %s, want Disabled", got)
	}
	if got := aws.ToString(m.byID["untagged-1"].State); got != "Enabled" {
		t.Fatalf("a mapping of another operation is %s, want Enabled", got)
	}
	if !containsAny(res.Warnings, "not restored") {
		t.Fatalf("warnings %v do not say what was not restored", res.Warnings)
	}
}

// A failed apply followed by a confirmed retry that RECORDS its mappings is settled: the tag search still disables the
// mapping the failed apply created, and no "not restored" warning is left.
func TestRollbackDoesNotReportAFailedApplyThatAConfirmedRetrySettled(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	f.syncRow(rbName("a"), model.StepFailed, "")
	f.syncWithResult(rbName("a"), `{"mappings":[]}`)
	f.block()
	created := rbMapping("tagged-1", 10)
	created.EventSourceMappingArn = aws.String("arn:aws:lambda:us-east-1:123456789012:event-source-mapping:tagged-1")
	m := newRBMappings(created)
	m.tags[aws.ToString(created.EventSourceMappingArn)] = map[string]string{triggers.OwnerTagKey: triggers.OwnerTagValue, triggers.OpTagKey: rbOp}

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if got := aws.ToString(m.byID["tagged-1"].State); got != "Disabled" {
		t.Fatalf("the mapping the failed apply created is %s, want Disabled", got)
	}
	if containsAny(res.Warnings, "not restored") {
		t.Fatalf("warnings %v report a failed apply that a recorded retry settled", res.Warnings)
	}
}

// A failed apply followed by a retry confirmed from AWS WITHOUT a record (the verify has no mappings): the tag search
// still runs and the warning stays, because the ledger does not know what the failed attempt changed.
func TestRollbackKeepsTheTagUndoWhenTheConfirmingRetryHasNoRecord(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	f.syncRow(rbName("a"), model.StepFailed, "")
	f.syncWithResult(rbName("a"), "")
	f.block()
	created := rbMapping("tagged-1", 10)
	created.EventSourceMappingArn = aws.String("arn:aws:lambda:us-east-1:123456789012:event-source-mapping:tagged-1")
	m := newRBMappings(created)
	m.tags[aws.ToString(created.EventSourceMappingArn)] = map[string]string{triggers.OwnerTagKey: triggers.OwnerTagValue, triggers.OpTagKey: rbOp}

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if got := aws.ToString(m.byID["tagged-1"].State); got != "Disabled" {
		t.Fatalf("the mapping the failed apply created is %s, want Disabled (warnings %v)", got, res.Warnings)
	}
	if !containsAny(res.Warnings, "not restored") {
		t.Fatalf("warnings %v do not say what was not restored", res.Warnings)
	}
}

// Production shape (op-1aaa681d08a2304a): the blocked deploy's FAILED SYNC_TRIGGERS, then a TAKEOVER by the next
// executor, then its RECONCILE restore. The undo must still run for the failed apply.
func TestRollbackUndoesAFailedApplyWhenAnotherExecutorTookOver(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	f.syncRow(rbName("a"), model.StepFailed, "")
	f.seq++
	take := model.Step{Key: model.Key{PK: rbPK, SK: model.StepSK(rbOp, f.seq)}, Kind: model.StepTakeover, Status: model.StepConfirmed, LeaseEpoch: 2}
	if err := f.old.Transact(f.t.Context(), store.Create(take)); err != nil {
		t.Fatal(err)
	}
	f.block()
	created := rbMapping("tagged-1", 10)
	created.EventSourceMappingArn = aws.String("arn:aws:lambda:us-east-1:123456789012:event-source-mapping:tagged-1")
	m := newRBMappings(created)
	m.tags[aws.ToString(created.EventSourceMappingArn)] = map[string]string{triggers.OwnerTagKey: triggers.OwnerTagValue, triggers.OpTagKey: rbOp}

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if got := aws.ToString(m.byID["tagged-1"].State); got != "Disabled" {
		t.Fatalf("the mapping the failed apply created is %s, want Disabled (warnings %v)", got, res.Warnings)
	}
}

// --- mappings moved off the unqualified function -----------------------------------------------------------------

func rbMovedMapping(id, arn string) *lambdatypes.EventSourceMappingConfiguration {
	return &lambdatypes.EventSourceMappingConfiguration{UUID: aws.String(id), BatchSize: aws.Int32(10), State: aws.String("Enabled"), FunctionArn: aws.String(arn)}
}

// rbMovedResult is a SYNC_TRIGGERS result: mapping "moved-1" was moved from the unqualified function to the alias and
// "old-1" had its batch changed.
func rbMovedResult(previous string) string {
	return `{"events":2,"mappings":[{"uuid":"moved-1","source":"sqs","moved":true,"previousFunction":"` + previous + `"},` +
		`{"uuid":"old-1","source":"sqs","previousBatchSize":10}],"mode":"apply"}`
}

// movedFixture is a failed deploy that applied code to $LATEST (when latestTouched) and synchronized triggers.
func movedFixture(t *testing.T, latestTouched bool, result string) *rbFx {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	if latestTouched {
		f.step(model.StepUpdateCode, model.StepConfirmed, map[string]any{"codeSha256": "x"})
	}
	f.moveToGreen("a", model.StepConfirmed)
	f.syncWithResult(rbName("a"), result)
	f.block()
	return f
}

// The deploy changed $LATEST and moved a mapping to the alias: putting it back on the unqualified function would deliver
// its events to the code of the failed deploy. The mapping stays on the alias (safe once the alias is back on the previous
// version), the other mappings are still restored, and the result says what was left.
func TestRollbackLeavesAMovedMappingOnTheAliasWhenTheDeployChangedLatest(t *testing.T) {
	alias := lambdaARN(rbName("a")) + ":live"
	f := movedFixture(t, true, rbMovedResult(rbName("a")))
	changed := rbMovedMapping("old-1", alias)
	changed.BatchSize = aws.Int32(5) // the sync changed it from 10
	m := newRBMappings(rbMovedMapping("moved-1", alias), changed)

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if got := aws.ToString(m.byID["moved-1"].FunctionArn); got != alias {
		t.Fatalf("the moved mapping delivers to %s, want it left on %s", got, alias)
	}
	for _, u := range m.updates {
		if aws.ToString(u.UUID) == "moved-1" {
			t.Fatalf("the moved mapping was written: %+v", u)
		}
	}
	restored := false
	for _, u := range m.updates {
		restored = restored || (aws.ToString(u.UUID) == "old-1" && aws.ToInt32(u.BatchSize) == 10)
	}
	if !restored {
		t.Fatal("the other mapping of the same sync was not restored")
	}
	if !containsAny(res.Warnings, "moved-1 left on :") {
		t.Fatalf("warnings %v do not name the mapping left on the alias", res.Warnings)
	}
}

// Without a change to $LATEST the old attachment is safe and the undo is the same as before.
func TestRollbackMovesAMovedMappingBackWhenLatestWasNotChanged(t *testing.T) {
	alias := lambdaARN(rbName("a")) + ":live"
	f := movedFixture(t, false, rbMovedResult(rbName("a")))
	m := newRBMappings(rbMovedMapping("moved-1", alias), rbMovedMapping("old-1", alias))

	res, err := f.rollbackWithTriggers(m)

	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if got := aws.ToString(m.byID["moved-1"].FunctionArn); got != lambdaARN(rbName("a")) {
		t.Fatalf("the moved mapping delivers to %s, want the unqualified function", got)
	}
	if containsAny(res.Warnings, "left on :") {
		t.Fatalf("warnings %v say a mapping was left on the alias", res.Warnings)
	}
}

// A previous function that carries a qualifier is not $LATEST: it is restored as before.
func TestRollbackMovesAMappingBackToAQualifiedPreviousFunction(t *testing.T) {
	alias := lambdaARN(rbName("a")) + ":live"
	f := movedFixture(t, true, rbMovedResult(rbName("a")+":other"))
	m := newRBMappings(rbMovedMapping("moved-1", alias), rbMovedMapping("old-1", alias))

	if _, err := f.rollbackWithTriggers(m); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := aws.ToString(m.byID["moved-1"].FunctionArn); got != lambdaARN(rbName("a")+":other") {
		t.Fatalf("the moved mapping delivers to %s, want the previous qualified function", got)
	}
}

// An alias the deploy created has no previous version: the rollback is refused before the triggers, as before, and no
// mapping is written.
func TestRollbackOfAnAliasTheDeployCreatedStillRefusesBeforeAnyMappingWrite(t *testing.T) {
	alias := lambdaARN(rbName("a")) + ":live"
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.step(model.StepUpdateCode, model.StepConfirmed, map[string]any{"codeSha256": "x"})
	f.moveToGreen("a", model.StepConfirmed) // no recordBaseline: the alias has no BlueVersion
	f.syncWithResult(rbName("a"), rbMovedResult(rbName("a")))
	f.block()
	m := newRBMappings(rbMovedMapping("moved-1", alias), rbMovedMapping("old-1", alias))

	_, err := f.rollbackWithTriggers(m)

	if err == nil {
		t.Fatal("rollback closed an alias without a previous version")
	}
	if len(m.updates) != 0 {
		t.Fatalf("%d mapping write(s) before the refusal", len(m.updates))
	}
}

// A mapping left on the alias still gets the batch settings it had before the deploy; only its attachment stays.
func TestRollbackRestoresTheFieldsOfAMappingLeftOnTheAlias(t *testing.T) {
	alias := lambdaARN(rbName("a")) + ":live"
	result := `{"events":1,"mappings":[{"uuid":"moved-1","source":"sqs","moved":true,"previousFunction":"` + rbName("a") + `","previousBatchSize":10}],"mode":"apply"}`
	f := movedFixture(t, true, result)
	moved := rbMovedMapping("moved-1", alias)
	moved.BatchSize = aws.Int32(5) // the sync changed it from 10
	m := newRBMappings(moved)

	if _, err := f.rollbackWithTriggers(m); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := aws.ToString(m.byID["moved-1"].FunctionArn); got != alias {
		t.Fatalf("the mapping delivers to %s, want it left on %s", got, alias)
	}
	if got := aws.ToInt32(m.byID["moved-1"].BatchSize); got != 10 {
		t.Fatalf("batch size %d, want the previous 10", got)
	}
}
