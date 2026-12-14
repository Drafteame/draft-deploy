package prune

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The typed errors of this package teach telemetry their error.class.
func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrInputsNotObserved) || errors.Is(err, ErrInvalidInput) {
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}
