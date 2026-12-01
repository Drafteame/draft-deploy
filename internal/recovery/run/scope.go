package run

import (
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// scopedBaseline is the part of the baseline a run can see: all of it for a
// whole-service package, only the selected function for a --function one.
func scopedBaseline(m model.Manifest, snap model.Snapshot) model.Snapshot {
	if m.Scope == "" {
		return snap
	}
	return snap.Only(func(k string) bool { return k == m.Scope })
}

// carryRest turns the observation of the scope into the new baseline of a --function
// run: the selected function as observed now (checked by checkFinal) plus every other
// function of the previous baseline, carried over untouched ("resto arrastrado"). The
// previous baseline is the one STATE points at (a close is what moves it). A
// whole-service package returns final unchanged.
func (x *executor) carryRest(final model.Snapshot) (model.Snapshot, error) {
	scope := x.s.Manifest.Scope
	if scope == "" {
		return final, nil
	}
	st := x.s.State
	doc, err := x.r.d.Baseline.Get(x.ctx, x.r.in.Service, x.r.in.Stage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err == nil && doc.Generation != st.Generation {
		err = fmt.Errorf("%w: the baseline STATE points at is generation %d, STATE is at %d", baseline.ErrIntegrity, doc.Generation, st.Generation)
	}
	if err != nil {
		return final, fmt.Errorf("run: read the baseline to carry over (--function %s): %w", scope, err)
	}
	return final.CarryOver(doc.Snapshot, func(k string) bool { return k == scope }), nil
}
