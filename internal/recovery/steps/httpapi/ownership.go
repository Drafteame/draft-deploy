package httpapi

import (
	"encoding/json"
	"sort"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Derive rebuilds the routes a RECONCILE step declared, for steps written before
// the routes were recorded. It gets the revision and the definition hash the step
// recorded and returns the routes only when they reproduce that hash (the hash
// covers the OpenAPI document, which holds every route). ok is false when they
// cannot be rebuilt: the record stays incomplete.
type Derive func(revision, openapiHash string) (routes []string, ok bool)

// Declarations reads, from the RECONCILE steps of a service, the routes each
// deploy declared and from which origin. A step that was never applied (FAILED)
// and a rollback (action restore) declare nothing. complete is false when a
// reconcile step's routes are unknown (no record and no derive, or derive failed).
func Declarations(steps []model.Step, derive Derive) (decls []apiv2.Declaration, complete bool) {
	complete = true
	for _, st := range steps {
		if st.Kind != model.StepReconcileHTTPAPI || st.Status == model.StepFailed {
			continue
		}
		var d struct {
			Action      string   `json:"action"`
			Revision    string   `json:"revision"`
			OpenAPIHash string   `json:"openapiHash"`
			Branch      string   `json:"branch"`
			Trigger     string   `json:"trigger"`
			Routes      []string `json:"routes"`
		}
		if json.Unmarshal([]byte(st.Desired), &d) != nil || d.Action != actionReconcile {
			continue
		}
		if !hasRoutesKey(st.Desired) {
			routes, ok := []string(nil), false
			if derive != nil {
				routes, ok = derive(d.Revision, d.OpenAPIHash)
			}
			if !ok {
				complete = false
				continue
			}
			decls = append(decls, apiv2.Declaration{Routes: routes, Revision: d.Revision, Epoch: st.LeaseEpoch})
			continue
		}
		decls = append(decls, apiv2.Declaration{
			Routes:   d.Routes,
			Origin:   apiv2.Origin{Branch: d.Branch, Trigger: d.Trigger},
			Revision: d.Revision,
			Epoch:    st.LeaseEpoch,
		})
	}
	return decls, complete
}

func hasRoutesKey(desired string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(desired), &m) != nil {
		return false
	}
	_, ok := m["routes"]
	return ok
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
