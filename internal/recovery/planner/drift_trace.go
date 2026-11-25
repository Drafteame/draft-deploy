package planner

import (
	"errors"
	"sort"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Telemetry for drift (planner packages open no spans; G1 does, see CONTRACTS
// "Span tree and owners"). G1 owns the drift.detected event and the blocked
// event; L3 only hands it typed data.

// DriftTraceInfo returns the drift part of telemetry.PlanInfo for the
// recovery.plan span: DriftDetected and DriftFunctions (distinct function keys
// that drifted, sorted; PlanInfo bounds the list). It carries no field names or
// values, so nothing secret can reach a span. G1 sets the other PlanInfo
// fields (counts from L2, IAM removals from L5) on the same struct:
//
//	info := planner.DriftTraceInfo(rep)
//	info.New, info.Unchanged = ...
//	ctx, end := telemetry.Start(ctx, telemetry.SpanPlan, info)
//
// and emits telemetry.Event(ctx, telemetry.EventDriftDetected, info) when
// rep.Drifted(). Which baseline was used (sha256, bytes) comes from S4:
// telemetry.BaselineInfo on recovery.baseline.get, not from this package.
func DriftTraceInfo(r DriftReport) telemetry.PlanInfo {
	seen := map[string]struct{}{}
	for _, d := range r.Drifts {
		seen[d.Function] = struct{}{}
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	sort.Strings(names)
	return telemetry.PlanInfo{DriftDetected: len(names) > 0, DriftFunctions: names}
}

func init() {
	// error.class of the drift sentinels: AWS does not match what the flow
	// expects (conflict); a missing baseline is not_found; a function the caller
	// did not observe is a validation error of the call.
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrDrift), errors.Is(err, ErrUnstableObservation):
			return telemetry.ClassConflict, true
		case errors.Is(err, ErrNoBaseline):
			return telemetry.ClassNotFound, true
		case errors.Is(err, ErrNotObserved):
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}
