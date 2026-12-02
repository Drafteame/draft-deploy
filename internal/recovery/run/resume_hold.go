package run

import (
	"encoding/json"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// A resumed run goes on with the hold of the stage the dead process had started: the window is judged from the moment the
// UPDATE_ALIAS that put the aliases at the stage percentage was CONFIRMED, not from the resume. The cap of the stage and the
// metrics read since the move are then the ones the first run would have had.
//
// The hold only continues when this process moved nothing for the stage (every function of the part was already at the stage
// when it took over) and every one of those moves left its time in the ledger. Anything else (a straggler moved now, a ledger
// written before the rows had the time) starts the window now, as a resume did before.

// moveDesired is the part of the desired state of an UPDATE_ALIAS row that the hold needs.
type moveDesired struct {
	Function     string `json:"function"`
	GreenPercent int    `json:"greenPercent"`
	Version      string `json:"version"`
}

// holdStart is when the hold of the stage at percent began for the functions of part: the latest CONFIRMED time of their moves
// to that percentage, or now when it cannot be told.
func (x *executor) holdStart(part []string, percent int) time.Time {
	now := x.r.clk.Now()
	if !x.resuming || len(part) == 0 {
		return now
	}
	x.mu.Lock()
	for _, k := range part {
		if m, ok := x.lastMove[k]; ok && m.GreenPercent == percent {
			x.mu.Unlock()
			return now // this process moved it: the window starts with the move
		}
	}
	x.mu.Unlock()
	rows, err := x.r.d.Store.ListSteps(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return now
	}
	var start time.Time
	for _, k := range part {
		p, _, _, err := x.splits(k)
		if err != nil {
			return now
		}
		var at int64
		for _, r := range rows {
			if r.Kind != model.StepUpdateAlias || r.Status != model.StepConfirmed || r.Function != p.Function || r.ConfirmedAt == 0 {
				continue
			}
			var d moveDesired
			if json.Unmarshal([]byte(r.Desired), &d) != nil || d.GreenPercent != percent || d.Version != p.Version {
				continue
			}
			at = max(at, r.ConfirmedAt)
		}
		if at == 0 {
			return now
		}
		if t := time.UnixMilli(at); t.After(start) {
			start = t
		}
	}
	if start.IsZero() || start.After(now) {
		return now
	}
	return start
}

// firstMove is the earliest CONFIRMED time of the UPDATE_ALIAS rows that put the functions of part at percent (the first stage
// of a plan), from the ledger; false when a resumed run has no row with a time to say. Only a resume reads the ledger.
func (x *executor) firstMove(part []string, percent int) (time.Time, bool) {
	if !x.resuming {
		return time.Time{}, false
	}
	rows, err := x.r.d.Store.ListSteps(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return time.Time{}, false
	}
	var first int64
	for _, k := range part {
		p, _, _, err := x.splits(k)
		if err != nil {
			continue
		}
		for _, r := range rows {
			if r.Kind != model.StepUpdateAlias || r.Status != model.StepConfirmed || r.Function != p.Function || r.ConfirmedAt == 0 {
				continue
			}
			var d moveDesired
			if json.Unmarshal([]byte(r.Desired), &d) != nil || d.GreenPercent != percent || d.Version != p.Version {
				continue
			}
			if first == 0 || r.ConfirmedAt < first {
				first = r.ConfirmedAt
			}
		}
	}
	if first == 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(first), true
}
