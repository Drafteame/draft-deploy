package httpapi

import "sort"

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

// Declaration is what one deploy recorded: the routes its PKL declared, from
// which branch and commit. Epoch orders the deploys of a service (the lease epoch
// of the ledger step): the highest one is the last declaration of a route.
type Declaration struct {
	Routes   []string // "METHOD path" keys
	Origin   Origin
	Revision string
	Epoch    int64
}

// Ownership is what the ledger says about the routes of an adopted HTTP API.
// It decides which live routes the PKL does not declare may be removed without
// the explicit flag. A route with no recorded declaration is never removed
// automatically (fail closed), and neither is any route while the record is
// incomplete (a deploy recorded before routes were kept and not backfilled).
type Ownership struct {
	// Origin of the deploy being checked.
	Origin Origin
	// Last is the last declaration of each route key.
	Last map[string]Declaration
	// Complete is false when some deploy's routes are unknown.
	Complete bool
}

// NewOwnership builds the ownership of one check from every declaration of the
// API. Declarations may come in any order.
func NewOwnership(origin Origin, decls []Declaration, complete bool) *Ownership {
	o := &Ownership{Origin: origin, Last: map[string]Declaration{}, Complete: complete}
	for _, d := range decls {
		for _, key := range d.Routes {
			if prev, ok := o.Last[key]; !ok || d.Epoch >= prev.Epoch {
				o.Last[key] = d
			}
		}
	}
	return o
}

// Removable returns the lost routes (live, not declared by the PKL being
// deployed) that this deploy may remove on its own:
//   - nothing when the record is incomplete or the deploy has no origin;
//   - a deploy from main removes any route a deploy declared (from main or a branch);
//   - a deploy from a branch removes only the routes its own branch declared.
//
// A deploy from a branch never removes what main or another branch declared.
// A route with no declaration is never returned.
func (o *Ownership) Removable(lost []string) []string {
	if o == nil || !o.Complete {
		return nil
	}
	var out []string
	for _, key := range lost {
		decl, ok := o.Last[key]
		if !ok {
			continue
		}
		switch {
		case o.Origin.IsMain():
			out = append(out, key)
		case o.Origin.Branch != "" && decl.Origin.Branch == o.Origin.Branch:
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}
