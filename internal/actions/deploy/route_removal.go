package deploy

import (
	"fmt"
	"os"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// routeRemovalReason validates the flags of `deploy --allow-route-removal --reason "..."` and
// returns the trimmed reason. Like --allow-iam-removal it needs a reason, it shares --reason
// (so it cannot be combined with --adopt-drift or --allow-iam-removal: one reason would
// answer two questions) and the reason is held to the adopt-reason rule because it is
// written to the CI log and, in the recoverable mode, to the OP.
func routeRemovalReason(opts Options) (string, error) {
	if opts.AdoptDrift || opts.AllowIAMRemoval {
		return "", fmt.Errorf("--allow-route-removal cannot be combined with --adopt-drift or --allow-iam-removal: they share --reason and each is a deploy of its own")
	}
	reason := strings.TrimSpace(opts.AdoptReason)
	if reason == "" {
		return "", fmt.Errorf("--allow-route-removal needs --reason: routes are not removed without saying why")
	}
	if err := recover.ValidateAdoptReason(opts.AdoptReason); err != nil {
		return "", fmt.Errorf("--allow-route-removal: %w", err)
	}
	return reason, nil
}

// applyRouteRemoval turns --allow-route-removal into httpapi.Desired.AllowRouteRemoval. The flag
// only means something for an HTTP API that draft-deploy did not create (httpApi.apiId): for any
// other service it is refused, so a deploy with the flag is never an ordinary deploy.
func applyRouteRemoval(opts Options, desired httpapi.Desired) (httpapi.Desired, string, error) {
	if !opts.AllowRouteRemoval {
		return desired, "", nil
	}
	reason, err := routeRemovalReason(opts)
	if err != nil {
		return desired, "", err
	}
	if !desired.Adopted {
		return desired, "", fmt.Errorf("--allow-route-removal needs a service whose HTTP API is referenced by apiId: the reimport guard only applies to an existing API that draft-deploy did not create")
	}
	desired.AllowRouteRemoval = true
	return desired, reason, nil
}

// routeRemovalLogLine is the CI log line of a deploy with --allow-route-removal. The actor is the one stored in the OP (a hash or a role).
func routeRemovalLogLine(actor telemetry.Actor, reason string, routes []string) string {
	return fmt.Sprintf("--allow-route-removal: the HTTP API reimport removes %d live route(s) the PKL does not declare (authorizers and authorized routes still block); actor=%s reason=%q routes=[%s]",
		len(routes), actor, reason, strings.Join(routes, ", "))
}

// classicActor is the actor of the log line in the classic mode, where there is no ledger: the same hash or role the recoverable mode stores.
func classicActor() telemetry.Actor { return recover.CancelActorFromEnv(os.Getenv) }
