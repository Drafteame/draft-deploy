package triggers_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

func onboardInput() triggers.SyncInput {
	in := syncInput()
	in.OnboardDeploy = true
	return in
}

func stateOf(e *env, function string) []string {
	var states []string
	for _, m := range e.aws.mappings {
		if aws.ToString(m.FunctionArn) == function {
			states = append(states, aws.ToString(m.State))
		}
	}
	return states
}

// A CloudFormation mapping retained from the Serverless stack stays on the unqualified function while the alias already has
// its own: two consumers of one queue. The sync disables it (never deletes it), records it and says so.
func TestAnEnabledMappingLeftOnTheUnqualifiedFunctionIsDisabledNotDeleted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMappingOn(fn+":live", queue, 5)
	e.aws.seedMappingOn(fn, queue, 5)
	var warnings []string
	in := syncInput()
	in.OnboardDeploy = true
	in.Warn = func(msg string) { warnings = append(warnings, msg) }
	res, err := e.steps(e.engine()).Sync(t.Context(), in)
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if len(e.aws.mappings) != 2 || e.aws.count("DeleteEventSourceMapping") != 0 {
		t.Fatalf("mappings = %d, deletes = %d: the duplicate must be kept", len(e.aws.mappings), e.aws.count("DeleteEventSourceMapping"))
	}
	if got := stateOf(e, fn); len(got) != 1 || got[0] != "Disabled" {
		t.Fatalf("unqualified mapping states = %v, want [Disabled]", got)
	}
	if got := stateOf(e, fn+":live"); len(got) != 1 || got[0] == "Disabled" {
		t.Fatalf("alias mapping states = %v, want it enabled", got)
	}
	changes, recorded := triggers.RecordedMappings(e.ledger()[0].Result)
	var dup *triggers.MappingChange
	for i := range changes {
		if changes[i].Duplicate {
			dup = &changes[i]
		}
	}
	if !recorded || dup == nil || !dup.Disabled || dup.Source != "sqs" {
		t.Fatalf("recorded = %+v (%v): the disabled duplicate must be in the result", changes, recorded)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "two consumers") {
		t.Fatalf("warnings = %v, want one about the duplicate", warnings)
	}
}

// The rollback enables the duplicate again, where it was.
func TestUndoEnablesTheDisabledDuplicateAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMappingOn(fn+":live", queue, 5)
	e.aws.seedMappingOn(fn, queue, 5)
	if _, err := e.steps(e.engine()).Sync(t.Context(), onboardInput()); err != nil {
		t.Fatal(err)
	}
	changes, _ := triggers.RecordedMappings(e.ledger()[0].Result)
	u, err := triggers.NewUndoer(e.engine(), e.aws, e.lease.Guard)
	if err != nil {
		t.Fatal(err)
	}
	in := triggers.UndoInput{Function: fn, Alias: "live", OpID: opID, Mappings: changes}
	if ok, _, err := u.VerifyUndo(in)(t.Context()); ok || err != nil {
		t.Fatalf("verify before undo: %v, %v; the duplicate is still disabled", ok, err)
	}
	if _, err := u.Undo(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(e, fn); len(got) != 1 || got[0] == "Disabled" {
		t.Fatalf("unqualified mapping states after undo = %v, want it enabled", got)
	}
	if ok, _, err := u.VerifyUndo(in)(t.Context()); !ok || err != nil {
		t.Fatalf("verify after undo: %v, %v", ok, err)
	}
}

// A duplicate that is already disabled is left alone and not recorded.
func TestADisabledDuplicateIsLeftAlone(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMappingOn(fn+":live", queue, 5)
	e.aws.seedMappingOn(fn, queue, 5)
	for _, m := range e.aws.mappings {
		if aws.ToString(m.FunctionArn) == fn {
			m.State = aws.String("Disabled")
		}
	}
	if _, err := e.steps(e.engine()).Sync(t.Context(), onboardInput()); err != nil {
		t.Fatal(err)
	}
	changes, _ := triggers.RecordedMappings(e.ledger()[0].Result)
	for _, c := range changes {
		if c.Duplicate {
			t.Fatalf("recorded = %+v: nothing to record for a disabled duplicate", changes)
		}
	}
}

// The verification does not accept a sync while an Enabled mapping of the source remains on the unqualified function.
func TestVerifySyncFailsWhileAnEnabledDuplicateRemains(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMappingOn(fn+":live", queue, 10)
	e.aws.seedMappingOn(fn, queue, 10)
	ok, _, err := e.steps(e.engine()).VerifySync(onboardInput())(t.Context())
	if ok || err != nil {
		t.Fatalf("verify = %v, %v, want false while the duplicate is enabled", ok, err)
	}
}

// A normal deploy (not the first after the onboarding) never looks for the duplicate: no extra read, nothing changed.
func TestANormalDeployDoesNotLookForADuplicate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMappingOn(fn+":live", queue, 5)
	e.aws.seedMappingOn(fn, queue, 5)
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(e, fn); len(got) != 1 || got[0] == "Disabled" {
		t.Fatalf("unqualified mapping states = %v, want it untouched", got)
	}
	// Only the alias list of findMapping: the unqualified function is not read.
	if n := e.aws.count("ListEventSourceMappings"); n != 1 {
		t.Fatalf("ListEventSourceMappings = %d, want 1", n)
	}
}
