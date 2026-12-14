package alias

import (
	"context"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Healthcheck invokes qualifier (a version number or the alias) once, synchronously, and
// judges the answer exactly as the steps of this package do (a function error, or with
// Params.Health.RequireHTTPStatus a non-2xx status, is a *HealthcheckError matching
// ErrHealthcheck). It writes NO ledger step and has no gate on the previous step: it is for a
// caller that wants an informative check outside the step sequence (R4's rollback, where one
// unhealthy function must not stop the check of the next). The caller runs the lease guard
// before it (it is a call to AWS) and decides what a failure means. It does not look at
// Params.Health.Enabled. A throttled invocation is retried in place, boundedly, with the
// controller's clock. The body of the answer is never put in the error.
func (c *Controller) Healthcheck(ctx context.Context, p Params, qualifier string) error {
	var info telemetry.ValidationInfo // measured by the steps, not needed here
	return c.healthcheck(ctx, p, qualifier, &info, false)
}
