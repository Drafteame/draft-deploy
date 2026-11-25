package planner

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The planner errors that describe a bad input or a rejected rule teach
// telemetry their error.class (G1 puts them on recovery.plan).
func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrClassifyInput), errors.Is(err, ErrIAMRemoval),
			errors.Is(err, ErrIAMReasonRequired), errors.Is(err, ErrIAMRemovalOnly):
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}
