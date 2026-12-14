package run

import (
	"encoding/json"
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
)

// splitLeftovers separates from the drift report the functions that a FAILED or
// ROLLED_BACK operation of this service created and left in AWS (the deploy created the
// function, a later step failed, the baseline never knew it): they are reported as
// leftovers, not as a change made outside the flow, so they never block. The next deploy
// that has the function in its package updates it and gives it its alias.
//
// The operations are read only when the report holds an "exists" false to true drift, and
// the answer is the ledger (a CONFIRMED CREATE_FUNCTION of that very function name). Any
// read that fails leaves the report as it is: drift blocks, as it always did.
func (r *runner) splitLeftovers(drift planner.DriftReport, observed model.Snapshot) planner.DriftReport {
	var candidates []string
	for _, d := range drift.Drifts {
		if d.Field == "exists" && d.Baseline == "false" && d.Observed == "true" {
			candidates = append(candidates, d.Function)
		}
	}
	if len(candidates) == 0 {
		return drift
	}
	ops, err := r.d.Store.ListOpsByStatus(r.ctx, r.pk, model.OpFailed, model.OpRolledBack)
	if err != nil {
		return drift
	}
	created := map[string]bool{}
	for _, op := range ops {
		steps, err := r.d.Store.ListSteps(r.ctx, r.pk, opIDOf(op.SK))
		if err != nil {
			return drift
		}
		for _, st := range steps {
			if st.Kind != model.StepCreateFunction || st.Status != model.StepConfirmed {
				continue
			}
			var d struct {
				Function string `json:"function"`
			}
			if json.Unmarshal([]byte(st.Desired), &d) == nil && d.Function != "" {
				created[d.Function] = true
			}
		}
	}
	return drift.SplitLeftovers(func(key string) bool { return created[observed.Functions[key].Name] })
}

// deleteCreatedOnFailed removes the functions this operation created, before it closes
// FAILED: the baseline of the operation says they did not exist, so nothing that stays in
// AWS under that name is part of any generation. It goes through the same gated step as
// `rollback` (lifecycle.DeleteCreated: a CONFIRMED CREATE_FUNCTION of the function in THIS
// operation, so a function that existed before can never be deleted). A refusal or a failed
// delete is a warning, not a block: the function stays as a leftover, which the drift gate
// tells apart from drift. A delete that left a step pending (INTENT or UNKNOWN) is returned:
// the operation must not close with it open.
func (x *executor) deleteCreatedOnFailed() error {
	for _, f := range x.plan.Functions {
		if f.Class != model.ClassCreate {
			continue
		}
		_, err := x.kit.Lifecycle.DeleteFunction(x.ctx, lifecycle.DeleteInput{
			Name: f.Name, Alias: x.r.in.Alias, Mode: lifecycle.DeleteCreated, CreatedInOp: x.opID,
		})
		switch {
		case err == nil, errors.Is(err, lifecycle.ErrNotCreatedByOperation):
		case len(x.kit.Engine.Open()) > 0:
			return err
		default:
			x.warn("function " + f.Key + " was created by this operation and could not be deleted: it stays as a leftover that the next deploy takes over")
		}
	}
	return nil
}
