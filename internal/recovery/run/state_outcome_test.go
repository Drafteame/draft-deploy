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
