package planner

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Telemetry for drift (planner packages open no spans; G1 does, see CONTRACTS
// "Span tree and owners"). G1 owns the drift.detected event and the blocked
// event; L3 only hands it typed data.

// DriftTraceInfo itself lives in trace.go (O1); both branches defined it.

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
