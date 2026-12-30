package httpapi

import (
	"encoding/json"
	"fmt"
	"sort"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Derive rebuilds the routes a RECONCILE step declared, for steps written before
// the routes were recorded. It gets the revision and the definition hash the step
// recorded and returns the routes only when they reproduce that hash (the hash
// covers the OpenAPI document, which holds every route). ok is false when they
// cannot be rebuilt.
type Derive func(revision, openapiHash string) (routes []string, ok bool)

// Resolve answers, for the live routes a deploy would drop (lost), which deploy
// declared each one. It reads the RECONCILE steps from the newest to the oldest and
// stops for each route as soon as its answer is known:
//   - a deploy from main removes a route that any declaration of it proves (the newest one found);
//   - a deploy from a branch removes a route only when its newest declaration is from that branch
//     and no declaration of main, or rebuilt without origin, exists anywhere in the history. That
//     needs the whole history, so such a route is answered only when the history is read to the end.
//
// A step that cannot be read might declare any route still open, so those routes are reported as
// unresolved with the reason; timeUp stops the reading the same way. A route no step declares is
// neither removable nor unresolved: it stays undeclared.
func Resolve(steps []model.Step, origin apiv2.Origin, lost []string, derive Derive, timeUp func() bool) apiv2.Resolution {
	res := apiv2.Resolution{Declared: map[string]apiv2.Declaration{}, Unresolved: map[string]string{}}
	open := map[string]bool{}
	for _, key := range lost {
		open[key] = true
	}
	if origin.Branch == "" && !origin.IsMain() {
		// A deploy with no branch owns nothing; main's rule is the only one that removes.
		open = map[string]bool{}
	}
	newest := map[string]apiv2.Declaration{} // branch deploys: the newest declaration of each route
	seen := map[string]bool{}
	mainSeen := map[string]bool{}
	broken := ""
	for _, st := range reconcileSteps(steps) {
		if len(open) == 0 {
			break
		}
		if timeUp != nil && timeUp() {
			broken = "the time limit of the ledger reading was reached"
			break
		}
		decl, ok := declaration(st, derive)
		if !ok {
			broken = fmt.Sprintf("the definition of the deploy at revision %s could not be rebuilt", revisionOf(st))
			break
		}
		for _, key := range sortedKeys(open) {
			if !contains(decl.Routes, key) {
				continue
			}
			if origin.IsMain() {
				res.Removable = append(res.Removable, key)
				res.Declared[key] = decl
				delete(open, key)
				continue
			}
			if decl.Origin.CountsAsMain() {
				mainSeen[key] = true
				delete(open, key)
				continue
			}
			if !seen[key] {
				seen[key] = true
				newest[key] = decl
				if decl.Origin.Branch != origin.Branch {
					delete(open, key) // another branch owns it now
				}
			}
		}
	}
	if broken != "" {
		for key := range open {
			res.Unresolved[key] = broken
		}
	} else if !origin.IsMain() {
		for key := range open {
			if seen[key] && !mainSeen[key] && newest[key].Origin.Branch == origin.Branch {
				res.Removable = append(res.Removable, key)
				res.Declared[key] = newest[key]
			}
		}
	}
	sort.Strings(res.Removable)
	return res
}

// reconcileSteps returns the RECONCILE steps that were applied (not FAILED, not a rollback),
// newest first by lease epoch.
func reconcileSteps(steps []model.Step) []model.Step {
	var out []model.Step
	for _, st := range steps {
		if st.Kind != model.StepReconcileHTTPAPI || st.Status == model.StepFailed {
			continue
		}
		var d struct {
			Action string `json:"action"`
		}
		if json.Unmarshal([]byte(st.Desired), &d) != nil || d.Action != actionReconcile {
			continue
		}
		out = append(out, st)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LeaseEpoch > out[j].LeaseEpoch })
	return out
}

// declaration is what a reconcile step declared: the routes it recorded, or the rebuilt ones
// for a step written before the routes were recorded (those have no origin).
func declaration(st model.Step, derive Derive) (apiv2.Declaration, bool) {
	var d struct {
		Revision    string   `json:"revision"`
		OpenAPIHash string   `json:"openapiHash"`
		Branch      string   `json:"branch"`
		Trigger     string   `json:"trigger"`
		Routes      []string `json:"routes"`
	}
	_ = json.Unmarshal([]byte(st.Desired), &d)
	if hasRoutesKey(st.Desired) {
		return apiv2.Declaration{Routes: d.Routes, Origin: apiv2.Origin{Branch: d.Branch, Trigger: d.Trigger}, Revision: d.Revision, Epoch: st.LeaseEpoch}, true
	}
	if derive == nil {
		return apiv2.Declaration{}, false
	}
	routes, ok := derive(d.Revision, d.OpenAPIHash)
	if !ok {
		return apiv2.Declaration{}, false
	}
	return apiv2.Declaration{Routes: routes, Revision: d.Revision, Epoch: st.LeaseEpoch}, true
}

func revisionOf(st model.Step) string {
	var d struct {
		Revision string `json:"revision"`
	}
	_ = json.Unmarshal([]byte(st.Desired), &d)
	return d.Revision
}

func hasRoutesKey(desired string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(desired), &m) != nil {
		return false
	}
	_, ok := m["routes"]
	return ok
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// routeKeys returns the route keys of a definition, sorted, for the step's Desired.
func routeKeys(routes []apiv2.Route) []string {
	keys := make([]string, 0, len(routes))
	for _, r := range routes {
		keys = append(keys, r.Key)
	}
	sort.Strings(keys)
	return keys
}
