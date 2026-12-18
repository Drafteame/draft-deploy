package triggers_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

func withEnabled(enabled bool) triggers.SyncInput {
	return triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: syncEvents(
		map[string]any{"sqs": map[string]any{"arn": queue, "batchSize": 5, "enabled": enabled}},
		map[string]any{"kinesis": map[string]any{"arn": stream, "batchSize": 5, "enabled": enabled}},
		map[string]any{"schedule": map[string]any{"name": "nightly", "rate": "rate(1 day)", "enabled": enabled}},
		map[string]any{"eventBridge": map[string]any{"name": "orders", "pattern": map[string]any{"source": []any{"orders"}}, "enabled": enabled}},
	)}
}

func ruleStateOf(enabled bool) ebtypes.RuleState {
	if enabled {
		return ebtypes.RuleStateEnabled
	}
	return ebtypes.RuleStateDisabled
}

func TestAnExplicitStateIsTheStateOfANewTrigger(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{true, false} {
		e := newEnv(t)
		var w warnings
		in := withEnabled(enabled)
		in.Warn = w.add
		if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		if len(e.aws.created) != 2 {
			t.Fatalf("creates = %d", len(e.aws.created))
		}
		for _, c := range e.aws.created {
			if c.Enabled == nil || *c.Enabled != enabled {
				t.Fatalf("enabled=%v: mapping created with Enabled = %v", enabled, c.Enabled)
			}
		}
		for _, name := range []string{fn + "-eb-orders", fn + "-schedule-nightly"} {
			if st := e.aws.rules[name].State; st != ruleStateOf(enabled) {
				t.Fatalf("enabled=%v: rule %s is %s", enabled, name, st)
			}
		}
		if len(w.msgs) != 0 {
			t.Fatalf("warnings = %v", w.msgs)
		}
	}
}

func TestAnExplicitStateIsAppliedToAnExistingTrigger(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{true, false} {
		e := newEnv(t)
		e.aws.seedMapping(queue, 5)
		e.aws.seedMapping(stream, 5)
		e.aws.setState(queue, map[bool]string{true: "Disabled", false: "Enabled"}[enabled])
		e.aws.setState(stream, map[bool]string{true: "Disabled", false: "Enabled"}[enabled])
		for _, name := range []string{fn + "-eb-orders", fn + "-schedule-nightly"} {
			e.aws.seedRule(name)
			e.aws.rules[name].State = ruleStateOf(!enabled)
		}
		var w warnings
		in := withEnabled(enabled)
		in.Warn = w.add
		s := e.steps(e.engine())
		if _, err := s.Sync(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		want := map[bool]string{true: "Enabled", false: "Disabled"}[enabled]
		for _, arn := range []string{queue, stream} {
			if got := e.aws.stateOf(arn); got != want {
				t.Fatalf("enabled=%v: mapping %s is %s", enabled, arn, got)
			}
		}
		for _, name := range []string{fn + "-eb-orders", fn + "-schedule-nightly"} {
			if st := e.aws.rules[name].State; st != ruleStateOf(enabled) {
				t.Fatalf("enabled=%v: rule %s is %s", enabled, name, st)
			}
		}
		if len(w.msgs) != 0 {
			t.Fatalf("an explicit state warns: %v", w.msgs)
		}
		if ok, _, err := s.VerifySync(in)(t.Context()); err != nil || !ok {
			t.Fatalf("enabled=%v: verify = %v, %v", enabled, ok, err)
		}
	}
}

func TestAnExistingTriggerAlreadyInTheExplicitStateIsNotToggled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(queue, 5)
	e.aws.setState(queue, "Disabled")
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: syncEvents(
		map[string]any{"sqs": map[string]any{"arn": queue, "batchSize": 5, "enabled": false}},
	)}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if e.aws.updated[0].Enabled != nil {
		t.Fatalf("the update sent Enabled = %v", *e.aws.updated[0].Enabled)
	}
	if ch := lastSyncChanges(t, e); len(ch) != 1 || ch[0].Disabled || ch[0].Reenabled {
		t.Fatalf("changes = %+v, want no state change", ch)
	}
}

func TestVerifyRejectsATriggerNotInTheExplicitState(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.steps(e.engine())
	in := withEnabled(false)
	if _, err := s.Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	e.aws.setState(queue, "Enabled")
	if ok, _, err := s.VerifySync(in)(t.Context()); err != nil || ok {
		t.Fatalf("verify with the mapping enabled = %v, %v; want not applied", ok, err)
	}
	e.aws.setState(queue, "Disabled")
	e.aws.rules[fn+"-schedule-nightly"].State = ebtypes.RuleStateEnabled
	if ok, _, err := s.VerifySync(in)(t.Context()); err != nil || ok {
		t.Fatalf("verify with the rule enabled = %v, %v; want not applied", ok, err)
	}
}

func TestUndoEnablesAgainAMappingTheSyncDisabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(queue, 5)
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: syncEvents(
		map[string]any{"sqs": map[string]any{"arn": queue, "batchSize": 5, "enabled": false}},
	)}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	changes := lastSyncChanges(t, e)
	if len(changes) != 1 || !changes[0].Disabled {
		t.Fatalf("changes = %+v, want one disabled mapping", changes)
	}
	undo := triggers.UndoInput{Function: fn, Alias: "live", Mappings: changes}
	if ok, _, err := e.undoer(e.engine()).VerifyUndo(undo)(t.Context()); err != nil || ok {
		t.Fatalf("verify undo with the mapping still disabled = %v, %v; want not done", ok, err)
	}
	if _, err := e.undoer(e.engine()).Undo(t.Context(), undo); err != nil {
		t.Fatal(err)
	}
	if got := e.aws.stateOf(queue); got != "Enabled" {
		t.Fatalf("state = %q after the undo, want Enabled", got)
	}
}

func TestAnExplicitTrueEnablesAMappingSomeoneElseDisabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(queue, 5)
	e.aws.setState(queue, "Disabled")
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: syncEvents(
		map[string]any{"sqs": map[string]any{"arn": queue, "batchSize": 5, "enabled": true}},
	)}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if aws.ToBool(e.aws.updated[0].Enabled) != true {
		t.Fatal("the update did not enable the mapping")
	}
	if e.aws.count("ListTags") != 0 {
		t.Fatal("an explicit state needs no owner tag")
	}
	if ch := lastSyncChanges(t, e); len(ch) != 1 || !ch[0].Reenabled {
		t.Fatalf("changes = %+v, want one re-enabled mapping", ch)
	}
}
