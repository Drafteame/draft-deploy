package pkgstore

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The typed errors of Verify teach telemetry their error.class, so a failed
// recovery.package.fetch span says whether the package was missing or invalid.
func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrPackageIncomplete), errors.Is(err, ErrZipMissing):
			return telemetry.ClassNotFound, true
		case errors.Is(err, ErrManifestTampered), errors.Is(err, ErrManifestVersion),
			errors.Is(err, ErrZipKeyOutsidePrefix), errors.Is(err, ErrZipTampered),
			errors.Is(err, ErrVersionIDMissing), errors.Is(err, ErrManifestIdentity),
			errors.Is(err, ErrZipTooLarge):
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}
