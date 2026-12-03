package triggers_test

import (
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

// warnings collects what Sync reports through SyncInput.Warn.
type warnings struct {
	mu   sync.Mutex
	msgs []string
}

func (w *warnings) add(m string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = append(w.msgs, m)
}

func (w *warnings) with(substr string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, m := range w.msgs {
		if strings.Contains(m, substr) {
			n++
		}
	}
	return n
}

func syncWithWarnings(w *warnings) triggers.SyncInput {
	in := syncInput()
	in.Warn = w.add
	return in
}

func TestANewRuleIsCreatedEnabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var w warnings
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncWithWarnings(&w)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{fn + "-eb-orders", fn + "-schedule-nightly"} {
		if st := e.aws.rules[name].State; st != ebtypes.RuleStateEnabled {
			t.Fatalf("new rule %s state = %s", name, st)
		}
	}
	if len(w.msgs) != 0 {
		t.Fatalf("warnings = %v", w.msgs)
	}
}

func TestAnUpdateKeepsARuleDisabledAndWarns(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rule := fn + "-eb-orders"
	e.aws.seedRule(rule)
	e.aws.rules[rule].State = ebtypes.RuleStateDisabled
	var w warnings
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncWithWarnings(&w)); err != nil {
		t.Fatal(err)
	}
	if st := e.aws.rules[rule].State; st != ebtypes.RuleStateDisabled {
		t.Fatalf("the disabled rule is now %s", st)
	}
	if w.with(rule) != 1 {
		t.Fatalf("warnings = %v", w.msgs)
	}
	// the schedule did not exist: created enabled, no warning for it
	if st := e.aws.rules[fn+"-schedule-nightly"].State; st != ebtypes.RuleStateEnabled {
		t.Fatalf("the new schedule is %s", st)
	}
}

func TestAnUpdateKeepsAnEnabledRuleEnabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rule := fn + "-eb-orders"
	e.aws.seedRule(rule)
	var w warnings
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncWithWarnings(&w)); err != nil {
		t.Fatal(err)
	}
	if st := e.aws.rules[rule].State; st != ebtypes.RuleStateEnabled {
		t.Fatalf("the enabled rule is now %s", st)
	}
	if len(w.msgs) != 0 {
		t.Fatalf("warnings = %v", w.msgs)
	}
}

func TestPutRuleSendsTheLiveState(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rule := fn + "-schedule-nightly"
	e.aws.seedRule(rule)
	e.aws.rules[rule].State = ebtypes.RuleStateDisabled
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	for _, p := range e.aws.puts {
		want := ebtypes.RuleStateEnabled
		if aws.ToString(p.Name) == rule {
			want = ebtypes.RuleStateDisabled
		}
		if p.State != want {
			t.Fatalf("PutRule %s sent state %s, want %s", aws.ToString(p.Name), p.State, want)
		}
	}
}

func TestVerifyAcceptsADisabledRuleItDidNotChange(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rule := fn + "-eb-orders"
	e.aws.seedRule(rule)
	e.aws.rules[rule].State = ebtypes.RuleStateDisabled
	s := e.steps(e.engine())
	if _, err := s.Sync(t.Context(), syncInput()); err != nil {
		t.Fatal(err)
	}
	ok, _, err := s.VerifySync(syncInput())(t.Context())
	if err != nil || !ok {
		t.Fatalf("verify = %v, %v: a rule left disabled is what the sync leaves", ok, err)
	}
}

func TestAnUpdateOfAMappingNeverSendsEnabled(t *testing.T) {
	t.Parallel()
	for name, ev := range map[string]map[string]any{
		"sqs":     {"sqs": map[string]any{"arn": queue, "batchSize": 5}},
		"kinesis": {"kinesis": map[string]any{"arn": stream, "batchSize": 5}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.aws.seedMapping(queue, 1)
			e.aws.seedMapping(stream, 1)
			var w warnings
			in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: syncEvents(ev), Warn: w.add}
			if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
				t.Fatal(err)
			}
			if len(e.aws.updated) != 1 {
				t.Fatalf("updates = %d", len(e.aws.updated))
			}
			if e.aws.updated[0].Enabled != nil {
				t.Fatalf("the update sent Enabled = %v", *e.aws.updated[0].Enabled)
			}
			if len(w.msgs) != 0 {
				t.Fatalf("warnings = %v", w.msgs)
			}
		})
	}
}

func TestADisabledMappingStaysDisabledAndWarns(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(queue, 1)
	for _, m := range e.aws.mappings {
		m.State = aws.String("Disabled")
	}
	var w warnings
	if _, err := e.steps(e.engine()).Sync(t.Context(), syncWithWarnings(&w)); err != nil {
		t.Fatal(err)
	}
	if e.aws.updated[0].Enabled != nil {
		t.Fatal("the update sent Enabled")
	}
	if w.with(queue) != 1 {
		t.Fatalf("warnings = %v", w.msgs)
	}
}

func TestANewMappingIsCreatedEnabled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: syncEvents(
		map[string]any{"sqs": map[string]any{"arn": queue, "batchSize": 5}},
		map[string]any{"kinesis": map[string]any{"arn": stream, "batchSize": 5}},
	)}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if len(e.aws.created) != 2 {
		t.Fatalf("creates = %d", len(e.aws.created))
	}
	for _, c := range e.aws.created {
		if c.Enabled == nil || !*c.Enabled {
			t.Fatalf("a new mapping was created with Enabled = %v", c.Enabled)
		}
	}
}

func syncEvents(ev ...map[string]any) []map[string]any { return ev }
