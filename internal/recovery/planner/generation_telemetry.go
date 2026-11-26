package planner

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// A stale package is a lost race with another deploy that closed first: class
// conflict. A generation that went backwards is an integrity problem: unknown
// (the default), it must not look like a retryable conflict.
func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrStalePackage) {
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}
