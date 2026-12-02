package run

import (
	"errors"
	"testing"
	"time"

	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func aliasRow(function string, status model.StepStatus, desired string) model.Step {
	return model.Step{Kind: model.StepUpdateAlias, Function: function, Status: status, Desired: desired}
}

const ownDesired = `{"alias":"live","blue":"1","function":"f","greenPercent":10,"version":"2"}`

// ownSplit recognizes a split only when an UPDATE_ALIAS row of the same function explains it exactly: the row is CONFIRMED or
// still pending, its alias, its version and the weight of its base version are the live ones, and nothing else is routed.
func TestOwnSplitNeedsAnExactStepOfTheFunction(t *testing.T) {
	own := map[string]float64{"1": 0.9}
	for name, tc := range map[string]struct {
		rows    []model.Step
		fn      string
		version string
		weights map[string]float64
		want    bool
	}{
		"confirmed step":               {[]model.Step{aliasRow("f", model.StepConfirmed, ownDesired)}, "f", "2", own, true},
		"intent step":                  {[]model.Step{aliasRow("f", model.StepIntent, ownDesired)}, "f", "2", own, true},
		"unknown step":                 {[]model.Step{aliasRow("f", model.StepUnknown, ownDesired)}, "f", "2", own, true},
		"base named by from":           {[]model.Step{aliasRow("f", model.StepConfirmed, `{"from":"1","function":"f","greenPercent":10,"version":"2"}`)}, "f", "2", own, true},
		"failed step explains nothing": {[]model.Step{aliasRow("f", model.StepFailed, ownDesired)}, "f", "2", own, false},
		"another live version":         {[]model.Step{aliasRow("f", model.StepConfirmed, ownDesired)}, "f", "3", own, false},
		"step of another function":     {[]model.Step{aliasRow("g", model.StepConfirmed, ownDesired)}, "f", "2", own, false},
		"step of another alias":        {[]model.Step{aliasRow("f", model.StepConfirmed, `{"alias":"beta","blue":"1","function":"f","greenPercent":10,"version":"2"}`)}, "f", "2", own, false},
		"step of another kind": {[]model.Step{{Kind: model.StepValidateStage, Function: "f", Status: model.StepConfirmed, Desired: ownDesired}},
			"f", "2", own, false},
		"another weight":              {[]model.Step{aliasRow("f", model.StepConfirmed, ownDesired)}, "f", "2", map[string]float64{"1": 0.91}, false},
		"the green weight, not blue":  {[]model.Step{aliasRow("f", model.StepConfirmed, ownDesired)}, "f", "2", map[string]float64{"1": 0.1}, false},
		"a third version also routed": {[]model.Step{aliasRow("f", model.StepConfirmed, ownDesired)}, "f", "2", map[string]float64{"1": 0.9, "5": 0.1}, false},
		"no additional weight":        {[]model.Step{aliasRow("f", model.StepConfirmed, ownDesired)}, "f", "2", nil, false},
		"step at 100 percent is no split": {[]model.Step{aliasRow("f", model.StepConfirmed, `{"alias":"live","blue":"1","function":"f","greenPercent":100,"version":"2"}`)},
			"f", "2", map[string]float64{"1": 0}, false},
		"step at 0 percent is no split": {[]model.Step{aliasRow("f", model.StepConfirmed, `{"alias":"live","blue":"1","function":"f","greenPercent":0,"version":"2"}`)},
			"f", "2", map[string]float64{"1": 1}, false},
		"unreadable desired": {[]model.Step{aliasRow("f", model.StepConfirmed, `not json`)}, "f", "2", own, false},
		"second step explains": {[]model.Step{aliasRow("f", model.StepConfirmed, `{"blue":"1","function":"f","greenPercent":50,"version":"2"}`),
			aliasRow("f", model.StepConfirmed, ownDesired)}, "f", "2", own, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ownSplit(tc.rows, tc.fn, "live", tc.version, tc.weights); got != tc.want {
				t.Fatalf("ownSplit = %v, want %v", got, tc.want)
			}
		})
	}
}

// Without a store there is no ledger to explain a split: the refusal of the preflight stands.
func TestCheckSplitAliasesWithoutAStoreRefuses(t *testing.T) {
	splits := []deployer.RoleCompatibilityError{{FunctionName: "svc-f", Alias: "live", SplitAlias: true}}
	if err := CheckSplitAliases(t.Context(), Deps{}, Input{}, splits); err == nil || err.Error() != splits[0].Error() {
		t.Fatalf("err = %v, want %v", err, splits[0])
	}
	if err := CheckSplitAliases(t.Context(), Deps{}, Input{}, nil); err != nil {
		t.Fatalf("nothing deferred, err = %v", err)
	}
}

// A canary move cut before its CONFIRM (the row is INTENT, the alias is already split in AWS) is verified against the routing the
// row asked for, base version 90 and new version 10 percent: AWS has exactly that, so the move is CONFIRMED and not sent again.
func TestResumeConfirmsAPendingCanaryMoveThatAWSHas(t *testing.T) {
	e, in, cw, d := pollService(t, 2, "dev", healthy(15*time.Second))
	sleep := d.Sleep
	s := cutAtPoll(t, e, in, d, cw, 1)
	var pending model.Step
	for _, r := range e.steps(t, s.r.opID) {
		if r.Kind == model.StepUpdateAlias && r.Function == e.names["f00"] {
			pending = r
		}
	}
	if pending.SK == "" {
		t.Fatal("no UPDATE_ALIAS row of f00")
	}
	e.requireRealSplit(t, "f00", "1", "2")
	e.setRowAttr(t, pending.SK, "status", &ddbtypes.AttributeValueMemberS{Value: string(model.StepIntent)})
	moves := e.lam.CallCount("UpdateAlias")
	rep, err := resumeAfterCut(t, e, in, d, cw, sleep)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", err, rep)
	}
	got, err := e.store.GetStep(t.Context(), rPK, s.r.opID, stepSeq(pending))
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.StepConfirmed {
		t.Fatalf("the pending canary move is %s, want CONFIRMED (AWS has the split it asked for)", got.Status)
	}
	if n := e.lam.CallCount("UpdateAlias") - moves; n != 2 {
		t.Fatalf("the resume sent %d UpdateAlias, want 2 (the move to 100 percent of each function; none to 10 again)", n)
	}
}

// What a scoped (--function) run carries over is the baseline STATE points at, and only when that baseline is of the generation
// STATE is at: another generation is an integrity failure, never carried.
func TestCarryRestRefusesABaselineOfAnotherGeneration(t *testing.T) {
	for name, tc := range map[string]struct {
		doc, state int64
		ok         bool
	}{"same generation": {3, 3, true}, "older baseline": {2, 3, false}, "newer baseline": {4, 3, false}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			e.pointStateAtBaselineOf(t, tc.doc, tc.state)
			x := &executor{ctx: t.Context(), s: &Session{Manifest: model.Manifest{Scope: "a"}, State: e.state(t)},
				r: &runner{d: Deps{Baseline: e.bl}, in: Input{Service: rService, Stage: rStage}}}
			_, err := x.carryRest(model.Snapshot{})
			if (err == nil) != tc.ok || (!tc.ok && !errors.Is(err, baseline.ErrIntegrity)) {
				t.Fatalf("err = %v, want ok=%v (ErrIntegrity when not)", err, tc.ok)
			}
		})
	}
}

// A deferred function whose alias is gone has no split to judge: it is not refused (the run then creates what is missing), and any
// other failure to read the alias is not swallowed.
func TestCheckSplitAliasesIgnoresAnAliasThatDoesNotExist(t *testing.T) {
	e, in, cw, d := pollService(t, 2, "dev", healthy(15*time.Second))
	cutAtPoll(t, e, in, d, cw, 1)
	gone := []deployer.RoleCompatibilityError{{FunctionName: rService + "-" + rStage + "-gone", Alias: "live", SplitAlias: true}}
	if err := CheckSplitAliases(t.Context(), d, in, gone); err != nil {
		t.Fatalf("an alias that does not exist was refused: %v", err)
	}
}

// A staged resume derives where the rollout is from the alias in AWS. An alias that still has the base version as primary and
// routes some traffic to the new one (not the shape a rollout of this run leaves) is neither "not moved" nor a stage: resume
// refuses it as drift and moves nothing.
func TestStagedResumeRefusesAnAliasThatIsNotTheShapeOfAStage(t *testing.T) {
	e, in, cw, d := pollService(t, 2, "dev", healthy(15*time.Second))
	sleep := d.Sleep
	cutAtPoll(t, e, in, d, cw, 1)
	e.setAlias(t, "f00", "1", map[string]float64{"2": 0.1})
	moves := e.lam.CallCount("UpdateAlias")
	_, err := resumeAfterCut(t, e, in, d, cw, sleep)
	if err == nil {
		t.Fatal("resume went on over an alias that routes to the new version from the base one")
	}
	if n := e.lam.CallCount("UpdateAlias"); n != moves {
		t.Fatalf("the refused resume sent %d UpdateAlias", n-moves)
	}
	if v, w := e.aliasShape(t, "f00"); v != "1" || w["2"] != 0.1 {
		t.Fatalf("alias of f00 = %s %v, want it left as it was", v, w)
	}
}
