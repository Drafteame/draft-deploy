package plan

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
)

func CompareHTTP(desired httpapi.Desired, observed httpapi.Observed) (changes []Change, warnings []Warning) {
	if observed.APIID == "" {
		return []Change{{Resource: ResourceIdentity{Type: "HTTP API", Name: desired.Name}, Action: Create}}, nil
	}
	routes := map[string]httpapi.Route{}
	for _, route := range desired.Routes {
		routes[route.Key] = route
	}
	integrations := map[string]httpapi.ObservedIntegration{}
	for _, integration := range observed.Integrations {
		integrations[integration.ID] = integration
	}
	seen := map[string]bool{}
	for _, route := range observed.Routes {
		key := route.RouteKey
		seen[key] = true
		resource := ResourceIdentity{Type: "HTTP route", Name: key}
		desiredRoute, ok := routes[key]
		if !ok {
			if observed.OwnershipConfirmed {
				changes = append(changes, Change{Resource: resource, Action: Delete})
			} else {
				warnings = append(warnings, Warning{Resource: &resource, Code: "route-delete-unverified", Message: "route is absent from PKL but API ownership was not explicitly confirmed; deletion was not proposed"})
			}
			continue
		}
		observedTarget := routeTarget(route, integrations)
		if observedTarget != desiredRoute.FunctionARN {
			changes = append(changes, Change{Resource: resource, Action: Update, Diffs: []Difference{{Field: "target", Observed: observedTarget, Desired: desiredRoute.FunctionARN}}})
		}
	}
	for key, route := range routes {
		if !seen[key] {
			changes = append(changes, Change{Resource: ResourceIdentity{Type: "HTTP route", Name: key}, Action: Create, Diffs: []Difference{{Field: "target", Desired: route.FunctionARN}}})
		}
	}
	if observed.AutoDeploy {
		id := ResourceIdentity{Type: "HTTP stage", Name: observed.Stage}
		changes = append(changes, Change{Resource: id, Action: Update, Diffs: []Difference{{Field: "autoDeploy", Observed: true, Desired: false}}})
	}
	if observed.CORSObserved && !reflect.DeepEqual(normalJSON(desired.CORS), normalJSON(observed.CORS)) {
		id := ResourceIdentity{Type: "HTTP stage", Name: observed.Stage}
		changes = append(changes, Change{Resource: id, Action: Update, Diffs: []Difference{{Field: "cors", Observed: normalJSON(observed.CORS), Desired: normalJSON(desired.CORS)}}})
	} else if !observed.CORSObserved {
		id := ResourceIdentity{Type: "HTTP stage", Name: observed.Stage}
		warnings = append(warnings, Warning{Resource: &id, Code: "cors-unverified", Message: "CORS configuration is not exposed by the current read adapter"})
	}
	if observed.Metrics != nil && *observed.Metrics != desired.Metrics {
		id := ResourceIdentity{Type: "HTTP stage", Name: observed.Stage}
		changes = append(changes, Change{Resource: id, Action: Update, Diffs: []Difference{{Field: "metrics", Observed: *observed.Metrics, Desired: desired.Metrics}}})
	}
	sort.Slice(changes, func(i, j int) bool { return resourceKey(changes[i].Resource) < resourceKey(changes[j].Resource) })
	return changes, warnings
}

// HTTPRoutesUnchanged lists the live routes the PKL declares as they are. The
// routes that are new or lost are the Create and Delete changes of CompareHTTP.
func HTTPRoutesUnchanged(desired httpapi.Desired, observed httpapi.Observed) []ResourceIdentity {
	unchanged, _, _ := httpapi.RouteDiff(desired, observed)
	var out []ResourceIdentity
	for _, key := range unchanged {
		out = append(out, ResourceIdentity{Type: "HTTP route", Name: key})
	}
	return out
}

// MappingConflictCode is the Code of the warning that says a mapping key is taken by another API or stage. `plan` ends
// with exit 1 when it has one: a deploy would refuse it before writing anything.
const MappingConflictCode = "mapping-conflict"

func CompareAPIMapping(desired httpapi.MappingSpec, observed []httpapi.ObservedMapping) (changes []Change, warnings []Warning) {
	resource := ResourceIdentity{Type: "HTTP mapping", Name: desired.DomainName + "/" + desired.Key}
	for _, mapping := range observed {
		if mapping.Key != desired.Key {
			continue
		}
		if mapping.APIID == desired.APIID && mapping.Stage == desired.Stage {
			return nil, nil
		}
		changes = append(changes, Change{Resource: resource, Action: Conflict, Diffs: []Difference{
			{Field: "apiId", Observed: mapping.APIID, Desired: desired.APIID},
			{Field: "stage", Observed: mapping.Stage, Desired: desired.Stage},
		}})
		owner := mapping.APIID
		if mapping.APIName != "" {
			owner = fmt.Sprintf("%s (%s)", mapping.APIID, mapping.APIName)
		}
		warnings = append(warnings, Warning{Resource: &resource, Code: MappingConflictCode, Message: fmt.Sprintf("mapping key %q on %s already points to API %s stage %s; it will not be overwritten", desired.Key, desired.DomainName, owner, mapping.Stage)})
		return changes, warnings
	}
	return []Change{{Resource: resource, Action: Create, Diffs: []Difference{
		{Field: "apiId", Desired: desired.APIID},
		{Field: "stage", Desired: desired.Stage},
		{Field: "mappingKey", Desired: desired.Key},
	}}}, nil
}

func routeTarget(route httpapi.ObservedRoute, integrations map[string]httpapi.ObservedIntegration) string {
	id := route.Integration
	if id == "" {
		id = strings.TrimPrefix(route.Target, "integrations/")
	}
	if integration, ok := integrations[id]; ok {
		return integration.FunctionARN
	}
	return id
}

func normalJSON(value any) any {
	if value == nil {
		return nil
	}
	b, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var normalized any
	if json.Unmarshal(b, &normalized) != nil {
		return value
	}
	return normalized
}
