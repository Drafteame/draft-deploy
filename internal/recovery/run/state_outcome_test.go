package run

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
)

// An outcome of a deploy that stopped with an operation open says where each function stands, in the same words for a clean SIGINT
// (interrupted), a deploy that met the split (busy, blocked.other) and an alias left split by an earlier deploy.
func TestStoppedDeployTellsWhereEachFunctionStands(t *testing.T) {
	fn := func(name, from, to string, percent int) outcome.Function {
		return outcome.Function{Name: "platform-test-dev-" + name, From: from, To: to, Percent: percent}
	}
	const split = "Live traffic is split: tracehttp 10% on v412 (new) · 90% on v411 (previous). Other functions unchanged."
	const resume = "Resume to finish the rollout, or roll back to v411. New deploys wait until then."
	splitFns := []outcome.Function{fn("tracehttp", "411", "412", 10), fn("eventtracktest", "565", "565", 0)}
	for _, tc := range []struct {
		name                          string
		err                           error
		rep                           Report
		id                            outcome.ID
		title, impact, kind, what, ac string
	}{
		{"interrupted with a split alias", fmt.Errorf("run: interrupted between steps: %w", context.Canceled),
			Report{OperationID: "op-1", Functions: splitFns}, outcome.Interrupted,
			"platform-test: the deploy was interrupted", split, "interrupted", "platform-test: the deploy was interrupted", resume},
		{"interrupted before any alias moved", fmt.Errorf("run: interrupted between steps: %w", context.Canceled),
			Report{OperationID: "op-1", Functions: []outcome.Function{fn("tracehttp", "411", "412", 0)}}, outcome.Interrupted,
			"platform-test: the deploy was interrupted", "Nothing changed, still on v411.", "interrupted", "platform-test: the deploy was interrupted",
			"Resume to finish the deploy, or roll back to stay on v411. New deploys wait until then."},
		{"busy with a split alias", &BusyError{OpID: "op-1", RunID: "9"}, Report{Observed: splitFns}, outcome.Busy,
			"platform-test was not deployed: another deploy is running", split, "live", "platform-test was not deployed: another deploy is running", ""},
		{"blocked.other with a split alias", &BlockedError{OpID: "op-1", Reason: model.BlockManualIntervention}, Report{OperationID: "op-1", Functions: splitFns}, outcome.BlockedOther,
			"platform-test is blocked", split, "live", "platform-test is blocked", resume},
		{"split alias left by an earlier deploy", fmt.Errorf("%w\nan earlier deploy left it", deployer.RoleCompatibilityError{FunctionName: "platform-test-dev-tracehttp", Alias: "live", SplitAlias: true}),
			Report{Observed: splitFns}, outcome.Interrupted,
			"tracehttp: the deploy was interrupted", split, "interrupted", "tracehttp: the deploy was interrupted", resume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := BuildOutcome(tc.err, tc.rep, "platform-test", "dev", outcome.Env{})
			if o.ID != tc.id || o.Title != tc.title || o.Impact != tc.impact || o.ImpactKind != tc.kind || o.What != tc.what {
				t.Fatalf("got %s\n title %q\n impact %q (%s)\n what %q\n action %q", o.ID, o.Title, o.Impact, o.ImpactKind, o.What, o.Action)
			}
			if tc.ac != "" && o.Action != tc.ac {
				t.Fatalf("action = %q, want %q", o.Action, tc.ac)
			}
			for _, f := range o.Functions {
				if f.Name == "" {
					t.Fatalf("function without a name: %+v", f)
				}
			}
		})
	}
}

// The share of traffic is told only while the deploy is stopped midway: after a rollback or a success the field is not in outcome.json.
func TestPercentIsOnlyForStoppedDeploys(t *testing.T) {
	rep := Report{Functions: []outcome.Function{{Name: "platform-test-dev-tracehttp", From: "411", To: "412", Percent: 50}}}
	o := BuildOutcome(&RolledBackError{OpID: "op-1", Cause: errors.New("x")}, rep, "platform-test", "dev", outcome.Env{})
	if len(o.Functions) != 1 || o.Functions[0].Percent != 0 {
		t.Fatalf("functions = %+v, want no percent after a rollback", o.Functions)
	}
	o = BuildOutcome(fmt.Errorf("stopped: %w", context.Canceled), rep, "platform-test", "dev", outcome.Env{})
	if o.Functions[0].Percent != 50 {
		t.Fatalf("functions = %+v, want the percent of an interrupted deploy", o.Functions)
	}
}

// functions[].result tells where each function stands: SPLIT while its alias splits traffic in a deploy stopped midway, MOVED when
// the alias is whole on the new version but the deploy did not finish, NOT_DEPLOYED when it never moved, and the usual SUCCEEDED,
// ROLLED_BACK and BLOCKED elsewhere. The share of traffic is only in the outcomes of a deploy stopped midway.
func TestFunctionResultTellsWhereTheFunctionStands(t *testing.T) {
	split := outcome.Function{Name: "platform-test-dev-tracehttp", From: "416", To: "417", Percent: 10}
	whole := outcome.Function{Name: "platform-test-dev-eventtracktest", From: "565", To: "566", Percent: 100}
	idle := outcome.Function{Name: "platform-test-dev-traceconsumer", From: "364", To: "365"}
	stopped := Report{OperationID: "op-1", Functions: []outcome.Function{split, whole, idle}}
	interrupted := fmt.Errorf("stopped: %w", context.Canceled)
	for _, tc := range []struct {
		name string
		err  error
		rep  Report
		want []string // result of split, whole, idle
		pct  []int
	}{
		{"interrupted with a split alias", interrupted, stopped, []string{"SPLIT", "MOVED", "NOT_DEPLOYED"}, []int{10, 100, 0}},
		{"blocked.other with a split alias", &BlockedError{OpID: "op-1", Reason: model.BlockManualIntervention}, stopped, []string{"SPLIT", "MOVED", "BLOCKED"}, []int{10, 100, 0}},
		{"blocked by drift is still blocked", &BlockedError{OpID: "op-1", Reason: model.BlockDrift, Cause: errors.New("drift")}, stopped, []string{"BLOCKED", "BLOCKED", "BLOCKED"}, []int{0, 0, 0}},
		{"rolled back", &RolledBackError{OpID: "op-1", Cause: errors.New("x")}, stopped, []string{"ROLLED_BACK", "ROLLED_BACK", "ROLLED_BACK"}, []int{0, 0, 0}},
		{"succeeded", nil, Report{Result: "SUCCEEDED", Functions: []outcome.Function{split, whole, idle}}, []string{"SUCCEEDED", "SUCCEEDED", "SUCCEEDED"}, []int{0, 0, 0}},
		{"failed before any alias moved", errors.New("boom"), Report{Functions: []outcome.Function{idle, idle, idle}}, []string{"NOT_DEPLOYED", "NOT_DEPLOYED", "NOT_DEPLOYED"}, []int{0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := BuildOutcome(tc.err, tc.rep, "platform-test", "dev", outcome.Env{})
			if len(o.Functions) != 3 {
				t.Fatalf("functions = %+v", o.Functions)
			}
			for i, f := range o.Functions {
				if f.Result != tc.want[i] || f.Percent != tc.pct[i] {
					t.Errorf("function %d (%s): result %q percent %d, want %q %d", i, f.Name, f.Result, f.Percent, tc.want[i], tc.pct[i])
				}
			}
		})
	}
}
