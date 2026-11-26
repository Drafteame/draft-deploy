package recover

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// healthchecks is the INFORMATIVE healthcheck of every function whose alias is back, run once
// ALL the aliases are back (never before the move). It writes no step and moves nothing: a
// failure is recorded in the result (RollbackResult.Unhealthy), the operation still closes
// ROLLED_BACK and the command exits with its own code. The healthcheck is the one configured
// for the function (RollbackInput.FunctionHealth, as the deploy computes it); a function with
// none is restored and a warning says so; SkipHealthcheck invokes nothing.
//
// It uses alias.Controller.Healthcheck (the invocation of the steps without a ledger step)
// and not ValidateService: that is a step, and a failed one blocks the next step of its kind
// (the engine has no AfterFailed there), so with two unhealthy functions only the first would
// be reported.
func (r *rollbacker) healthchecks() error {
	if len(r.res.Restored) == 0 {
		return nil
	}
	if r.in.SkipHealthcheck {
		r.warn("the healthcheck was skipped (--skip-healthcheck): the restored aliases were not invoked")
		return nil
	}
	for _, name := range r.res.Restored {
		h, ok := r.in.FunctionHealth[name]
		if !ok || !h.Enabled {
			r.warn("no healthcheck is configured for %s: it was restored without one", name)
			continue
		}
		if err := r.lease.Guard(); err != nil { // rule 5: right before the call to AWS
			return err
		}
		if err := r.kit.alias.Healthcheck(r.work, alias.Params{Function: name, Alias: r.aliasOf[name], Health: h}, r.aliasOf[name]); err != nil {
			r.res.Unhealthy = append(r.res.Unhealthy, name+": "+healthReason(err))
		}
	}
	return nil
}

// healthReason says why in words that never carry the body of the answer.
func healthReason(err error) string {
	var he *alias.HealthcheckError
	if errors.As(err, &he) {
		if he.Cause != nil {
			return he.Reason + " (" + telemetry.ClassifyError(he.Cause) + ")"
		}
		return he.Reason
	}
	return "invocation failed (" + telemetry.ClassifyError(err) + ")"
}
