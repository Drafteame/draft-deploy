package recover

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// The state of a lane is the furthest point its ledger CONFIRMED: an open or FAILED row never advances it, a new move leaves the
// stage it was at, and a global or TAKEOVER row belongs to no lane.
func TestStatusFunctionsOfTheStateOfOneLane(t *testing.T) {
	n := int64(0)
	row := func(kind model.StepKind, status model.StepStatus, desired string) StatusStep {
		n++
		return StatusStep{Number: n, Kind: kind, Status: status, Desired: desired, Function: "f"}
	}
	move := func(status model.StepStatus, pct string) StatusStep {
		return row(model.StepUpdateAlias, status, `{"greenPercent":`+pct+`}`)
	}
	for name, tc := range map[string]struct {
		steps    func() []StatusStep
		state    string
		openStep int64
	}{
		"a confirmed move to a stage": {func() []StatusStep { return []StatusStep{move(model.StepConfirmed, "10")} }, "MOVED", 0},
		"stage validated": {func() []StatusStep {
			return []StatusStep{move(model.StepConfirmed, "10"), row(model.StepValidateStage, model.StepConfirmed, "")}
		}, "STAGE_VALIDATED", 0},
		"the next move leaves the validated stage": {func() []StatusStep {
			return []StatusStep{move(model.StepConfirmed, "10"), row(model.StepValidateStage, model.StepConfirmed, ""), move(model.StepConfirmed, "50")}
		}, "MOVED", 0},
		"a validation with no move is not a stage": {func() []StatusStep {
			return []StatusStep{row(model.StepValidateStage, model.StepConfirmed, "")}
		}, "BUILDING", 0},
		"at 100": {func() []StatusStep {
			return []StatusStep{move(model.StepConfirmed, "10"), move(model.StepConfirmed, "100")}
		}, "AT_100", 0},
		"a move to 50 is not 100": {func() []StatusStep { return []StatusStep{move(model.StepConfirmed, "50")} }, "MOVED", 0},
		"the move to 100 is only open": {func() []StatusStep {
			return []StatusStep{move(model.StepConfirmed, "10"), move(model.StepIntent, "100")}
		}, "MOVED", 2},
		"the move to 100 failed": {func() []StatusStep {
			return []StatusStep{move(model.StepConfirmed, "10"), move(model.StepFailed, "100")}
		}, "MOVED", 0},
		"service validated": {func() []StatusStep {
			return []StatusStep{move(model.StepConfirmed, "100"), row(model.StepValidateService, model.StepConfirmed, "")}
		}, "SERVICE_VALIDATED", 0},
		"service validation open": {func() []StatusStep {
			return []StatusStep{move(model.StepConfirmed, "100"), row(model.StepValidateService, model.StepUnknown, "")}
		}, "AT_100", 2},
		"an open row that was closed afterwards": {func() []StatusStep {
			return []StatusStep{row(model.StepPublishVersion, model.StepIntent, ""), row(model.StepPublishVersion, model.StepConfirmed, "")}
		}, "BUILDING", 0},
		"published only": {func() []StatusStep { return []StatusStep{row(model.StepPublishVersion, model.StepConfirmed, "")} }, "BUILDING", 0},
		"preflight only": {func() []StatusStep { return []StatusStep{row(model.StepPreflight, model.StepConfirmed, "")} }, "BUILDING", 0},
		"published and preflighted": {func() []StatusStep {
			return []StatusStep{row(model.StepPublishVersion, model.StepConfirmed, ""), row(model.StepPreflight, model.StepConfirmed, "")}
		}, "BUILT", 0},
	} {
		t.Run(name, func(t *testing.T) {
			n = 0
			got := statusFunctionsOf(tc.steps())
			if len(got) != 1 || got[0].State != tc.state || got[0].Open != tc.openStep {
				t.Fatalf("lanes = %+v, want one in %s with open step %d", got, tc.state, tc.openStep)
			}
		})
	}
	if got := statusFunctionsOf([]StatusStep{{Number: 1, Kind: model.StepTakeover, Status: model.StepConfirmed, Function: "f"}}); len(got) != 0 {
		t.Fatalf("a TAKEOVER row made a lane: %+v", got)
	}
}
