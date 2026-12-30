package httpapi

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// ReimportBlockedError reports what a reimport of an adopted HTTP API would
// destroy or bypass. The reimport overwrites the API with the PKL definition:
// routes the PKL does not declare disappear and authorizers are not part of the
// generated definition, so the guard refuses to continue until they are dealt
// with. Plan and deploy return the same error.
type ReimportBlockedError struct {
	APIID            string
	Authorizers      []string // "name (TYPE)"
	AuthorizedRoutes []string // "ROUTE (AuthorizationType)"
	UndeclaredRoutes []string // live routes the PKL does not declare
	// UnresolvedRoutes are the live routes the PKL does not declare whose owner the
	// ledger could not determine ("ROUTE (reason)"): they block like the others.
	UnresolvedRoutes []string
}

func (e *ReimportBlockedError) Error() string {
	var parts []string
	if len(e.Authorizers) > 0 {
		parts = append(parts, "authorizers: "+strings.Join(e.Authorizers, ", "))
	}
	if len(e.AuthorizedRoutes) > 0 {
		parts = append(parts, "routes with authorization: "+strings.Join(e.AuthorizedRoutes, ", "))
	}
	if len(e.UndeclaredRoutes) > 0 {
		parts = append(parts, "live routes not declared in service.pkl: "+strings.Join(e.UndeclaredRoutes, ", "))
	}
	if len(e.UnresolvedRoutes) > 0 {
		parts = append(parts, "owner of these live routes not determined: "+strings.Join(e.UnresolvedRoutes, ", ")+
			"; check that nothing uses them, then deploy again with --allow-route-removal and --reason to remove them, or declare them in service.pkl")
	}
	return fmt.Sprintf("refusing to reimport HTTP API %s: %s", e.APIID, strings.Join(parts, "; "))
}

// RouteDiff compares the live routes with the routes the PKL declares.
func RouteDiff(desired Desired, observed Observed) (unchanged, created, lost []string) {
	declared := map[string]bool{}
	for _, route := range desired.Routes {
		declared[route.Key] = true
	}
	live := map[string]bool{}
	for _, route := range observed.Routes {
		live[route.RouteKey] = true
		if declared[route.RouteKey] {
			unchanged = append(unchanged, route.RouteKey)
		} else {
			lost = append(lost, route.RouteKey)
		}
	}
	for key := range declared {
		if !live[key] {
			created = append(created, key)
		}
	}
	sort.Strings(unchanged)
	sort.Strings(created)
	sort.Strings(lost)
	return unchanged, created, lost
}

// CheckReimportSafe is the single decision used by plan and deploy. It applies
// only to an adopted API (desired.Adopted): one draft-deploy created itself
// carries only what the PKL declares. Live routes the PKL does not declare block
// unless desired.AllowRouteRemoval is set; authorizers and routes with
// authorization block always.
func CheckReimportSafe(observed Observed, authorizers []ObservedAuthorizer, desired Desired) error {
	if !desired.Adopted {
		return nil
	}
	blocked := &ReimportBlockedError{APIID: observed.APIID}
	for _, authorizer := range authorizers {
		name := authorizer.Name
		if name == "" {
			name = authorizer.ID
		}
		blocked.Authorizers = append(blocked.Authorizers, fmt.Sprintf("%s (%s)", name, authorizer.Type))
	}
	for _, route := range observed.Routes {
		if (route.AuthorizationType != "" && route.AuthorizationType != "NONE") || route.AuthorizerID != "" {
			kind := route.AuthorizationType
			if kind == "" {
				kind = "NONE"
			}
			blocked.AuthorizedRoutes = append(blocked.AuthorizedRoutes, fmt.Sprintf("%s (%s)", route.RouteKey, kind))
		}
	}
	if _, _, lost := RouteDiff(desired, observed); !desired.AllowRouteRemoval {
		blocked.UndeclaredRoutes = subtract(lost, desired.Resolved.removable())
		for _, key := range blocked.UndeclaredRoutes {
			if reason, ok := desired.Resolved.unresolvedReason(key); ok {
				blocked.UnresolvedRoutes = append(blocked.UnresolvedRoutes, key+" ("+reason+")")
			}
		}
	}
	sort.Strings(blocked.Authorizers)
	sort.Strings(blocked.AuthorizedRoutes)
	if len(blocked.Authorizers)+len(blocked.AuthorizedRoutes)+len(blocked.UndeclaredRoutes) == 0 {
		return nil
	}
	return blocked
}

// CheckReimport reads the authorizers of an adopted API and applies
// CheckReimportSafe. A client that cannot read authorizers, or a failed read,
// fails the check: the guard never assumes there are none.
func CheckReimport(ctx context.Context, client APIGatewayV2, observed Observed, desired Desired) error {
	if !desired.Adopted {
		return nil
	}
	reader, ok := client.(AuthorizerReader)
	if !ok {
		return fmt.Errorf("reading authorizers of HTTP API %s: authorizer reader is unavailable", observed.APIID)
	}
	var authorizers []ObservedAuthorizer
	for token := ""; ; {
		page, err := reader.ListAuthorizers(ctx, observed.APIID, token)
		if err != nil {
			return fmt.Errorf("reading authorizers of HTTP API %s: %w", observed.APIID, err)
		}
		authorizers = append(authorizers, page.Items...)
		if page.Next == "" {
			break
		}
		token = page.Next
	}
	return CheckReimportSafe(observed, authorizers, desired)
}

// RoutesToRemove lists the live routes of an adopted API that the reimport drops:
// all of the lost ones with desired.AllowRouteRemoval, else only those the
// ledger answer proves a deploy declared (desired.Resolved.Removable). Anything else
// is left to CheckReimportSafe, which blocks on it.
func RoutesToRemove(observed Observed, desired Desired) []string {
	if !desired.Adopted {
		return nil
	}
	_, _, lost := RouteDiff(desired, observed)
	if desired.AllowRouteRemoval {
		return lost
	}
	return desired.Resolved.removable()
}

// subtract returns the keys of all that are not in drop, in order.
func subtract(all, drop []string) []string {
	skip := make(map[string]bool, len(drop))
	for _, k := range drop {
		skip[k] = true
	}
	var out []string
	for _, k := range all {
		if !skip[k] {
			out = append(out, k)
		}
	}
	return out
}
