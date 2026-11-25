package baseline

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The typed errors of this package teach telemetry their error.class, so the
// recovery.baseline.put/.get spans of a failed call carry a useful class.
func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrAlreadyExists), errors.Is(err, ErrConcurrentWrite):
			return telemetry.ClassConflict, true
		case errors.Is(err, ErrNotFound):
			return telemetry.ClassNotFound, true
		case errors.Is(err, ErrIntegrity), errors.Is(err, ErrIncompatible), errors.Is(err, ErrInvalidInput):
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}
