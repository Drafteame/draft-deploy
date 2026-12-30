package deploy

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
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

// routeOwnership reads, from the ledger, the routes every earlier deploy of the service declared, and the origin of this
// deploy. Read only. Steps written before the routes were recorded make the record incomplete: nothing is removed
// automatically then (fail closed), until they are backfilled.
func (r *Recovery) routeOwnership(ctx context.Context, rcfg recovery.Config, rr recoveryRun) (*httpapi.Ownership, error) {
	if !rr.httpAPI.Adopted {
		return nil, nil
	}
	if r.RouteOwnership != nil {
		return r.RouteOwnership(ctx, rcfg, rr)
	}
	st, err := store.New(awsclient.DynamoDB(rr.cfg), rcfg.StateTable)
	if err != nil {
		return nil, fmt.Errorf("reading the HTTP API routes declared by earlier deploys: %w", err)
	}
	pk := model.PartitionKey(rr.accountID, rr.cfg.Region, rr.svcCfg.Name, rr.svcCfg.Stage)
	steps, err := st.ListStepsOfKind(ctx, pk, model.StepReconcileHTTPAPI)
	if err != nil {
		return nil, fmt.Errorf("reading the HTTP API routes declared by earlier deploys: %w", err)
	}
	var unknown []string
	derive := backfillDerive(gitDefinitionAt(ctx, rr.serviceDir, rr.svcCfg.Stage, rr.accountID, rr.cfg.Region),
		func(revision string, err error) { unknown = append(unknown, fmt.Sprintf("%s: %v", revision, err)) })
	decls, complete := httpapisteps.Declarations(steps, derive)
	if !complete {
		log.Warnf("the HTTP API routes of earlier deploys are not all known, so no route is removed without the flag: %s", strings.Join(unknown, "; "))
	}
	origin := httpapi.Origin{Branch: run.DeployBranch(r.env), Trigger: run.DeployTrigger(r.env)}
	return httpapi.NewOwnership(origin, decls, complete), nil
}

// automaticRouteRemovalLogLine is the CI log line of routes removed without the flag: each one with the deploy that
// declared it (branch, trigger, revision), so the removal is traceable.
func automaticRouteRemovalLogLine(routes []string, own *httpapi.Ownership) string {
	parts := make([]string, 0, len(routes))
	for _, key := range routes {
		d := own.Last[key]
		parts = append(parts, fmt.Sprintf("%s (declared by branch=%q trigger=%q revision=%q)", key, d.Origin.Branch, d.Origin.Trigger, d.Revision))
	}
	return fmt.Sprintf("the HTTP API reimport removes %d live route(s) that an earlier deploy declared and the PKL no longer does (automatic, no flag): %s",
		len(routes), strings.Join(parts, "; "))
}

// routeRemovalWarning is the warning of a successful deploy that removed live routes: the flagged removal names the
// reason, the automatic one names the deploy that declared each route.
func routeRemovalWarning(d httpapi.Desired, in run.Input) string {
	if d.AllowRouteRemoval {
		return routeRemovalLogLine(in.RouteRemovalActor, in.RouteRemovalReason, d.RoutesToRemove)
	}
	return automaticRouteRemovalLogLine(d.RoutesToRemove, d.Ownership)
}
