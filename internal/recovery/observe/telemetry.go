package observe

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The typed errors of this package teach telemetry their error.class.
func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrInvalidInput):
			return telemetry.ClassValidation, true
		case errors.Is(err, ErrFunctionVanished):
			return telemetry.ClassNotFound, true
		case errors.Is(err, ErrAliasVersionNotListed):
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}
