package planner

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Telemetry for drift: DriftTraceInfo (trace.go, O1) turns a DriftReport into
// the drift part of telemetry.PlanInfo; G1 owns the drift.detected event. Which
// baseline was used (sha256, bytes) comes from S4 (telemetry.BaselineInfo on
// recovery.baseline.get).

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
