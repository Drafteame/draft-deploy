package httpapi

import "context"

// Origin is where a deploy comes from: the branch it deploys (DEPLOY_BRANCH) and
// what started it (DEPLOY_TRIGGER: manual, merge, tag or recover).
type Origin struct {
	Branch  string
	Trigger string
}

// DefaultBranch is the branch whose deploys remove the routes other branches declared.
const DefaultBranch = "main"

// IsMain reports whether the deploy comes from the default branch: a deploy of
// main, a merge into it, or a release tag (tags point to commits on main).
func (o Origin) IsMain() bool {
	return o.Branch == DefaultBranch || o.Trigger == "merge" || o.Trigger == "tag"
}

// CountsAsMain reports whether a declaration recorded with this origin is main's:
// a deploy of main, a merge or a tag, or a declaration rebuilt from an earlier
// revision, which has no origin and is counted as main.
func (o Origin) CountsAsMain() bool {
	return o.Branch == "" || o.IsMain()
}

// Declaration is what one deploy recorded: the routes its PKL declared, from
// which origin and commit. Epoch orders the deploys of a service (the lease epoch
// of the ledger step).
type Declaration struct {
	Routes   []string // "METHOD path" keys
	Origin   Origin
	Revision string
	Epoch    int64
}

// Resolution is the ledger's answer for the live routes a deploy would drop.
type Resolution struct {
	// Removable are the routes this deploy may remove without the flag, sorted.
	// Declared holds the declaration that proves each one.
	Removable []string
	Declared  map[string]Declaration
	// Unresolved are the routes whose owner could not be determined, with the
	// reason. They stay blocked: nothing is removed for them without the flag.
	Unresolved map[string]string
}

// Owner answers Resolution for the routes lost. It reads the ledger only as far
// as the answer needs. Preflight calls it at most once per deploy, and only when
// some live route would be dropped and AllowRouteRemoval is not set.
type Owner func(ctx context.Context, lost []string) (Resolution, error)

// removable returns the removable routes; nil-safe.
func (r *Resolution) removable() []string {
	if r == nil {
		return nil
	}
	return r.Removable
}

// unresolvedReason returns why a route's owner is unknown, if it is; nil-safe.
func (r *Resolution) unresolvedReason(key string) (string, bool) {
	if r == nil {
		return "", false
	}
	reason, ok := r.Unresolved[key]
	return reason, ok
}
