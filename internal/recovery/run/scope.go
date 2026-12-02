package run

import (
	"fmt"
	"slices"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// inScope reports whether the run sees function k: the selected one for a --function
// package, every function but the skipped ones (disabled for the stage) otherwise.
func inScope(m model.Manifest, k string) bool {
	if m.Scope != "" {
		return k == m.Scope
	}
	return !slices.Contains(m.Skipped, k)
}

// scopedBaseline is the part of the baseline a run can see: all of it for a
// whole-service package, less its skipped functions; only the selected function for
// a --function one. What is out of sight is never compared, planned or deleted.
func scopedBaseline(m model.Manifest, snap model.Snapshot) model.Snapshot {
	if m.Scope == "" && len(m.Skipped) == 0 {
		return snap
	}
	return snap.Only(func(k string) bool { return inScope(m, k) })
}

// carryRest turns the observation of the scope into the new baseline of a --function
// run: the selected function as observed now (checked by checkFinal) plus every other
// function of the previous baseline, carried over untouched ("resto arrastrado"). The
// previous baseline is the one STATE points at (a close is what moves it). A
// whole-service package returns final unchanged.
func (x *executor) carryRest(final model.Snapshot) (model.Snapshot, error) {
	m := x.s.Manifest
	if m.Scope == "" && len(m.Skipped) == 0 {
		return final, nil
	}
	st := x.s.State
	doc, err := x.r.d.Baseline.Get(x.ctx, x.r.in.Service, x.r.in.Stage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err == nil && doc.Generation != st.Generation {
		err = fmt.Errorf("%w: the baseline STATE points at is generation %d, STATE is at %d", baseline.ErrIntegrity, doc.Generation, st.Generation)
	}
	if err != nil {
		return final, fmt.Errorf("run: read the baseline to carry over (scope %q, skipped %v): %w", m.Scope, m.Skipped, err)
	}
	return final.CarryOver(doc.Snapshot, func(k string) bool { return inScope(m, k) }), nil
}
