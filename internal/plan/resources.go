package plan

import (
	"encoding/json"
	"reflect"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type ResourceObservation struct {
	Exists          bool
	ManagedBy, Name string
	Trust           []string
	Policies        map[string]map[string]any
}

// ResourceChanges plans declared resources. External references are warnings,
// never executable creates or updates.
func ResourceChanges(service *config.ServiceConfig, observed map[string]ResourceObservation) ([]Change, []Warning, error) {
	if err := service.Validate(); err != nil {
		return nil, nil, err
	}
	if service.Resources == nil {
		return nil, nil, nil
	}
	var changes []Change
	var warnings []Warning
	add := func(kind, key string, spec config.ResourceSpec) {
		identity := ResourceIdentity{Type: kind, Name: service.ResourceName(key)}
		if spec.Ref != "" {
			warnings = append(warnings, Warning{Resource: &identity, Code: "external-reference", Message: "resource is managed by infrastructure"})
			return
		}
		state, ok := observed[identity.Name]
		if !ok || !state.Exists {
			changes = append(changes, Change{Resource: identity, Action: Create})
			return
		}
		if state.ManagedBy != config.ManagedBy {
			changes = append(changes, Change{Resource: identity, Action: Conflict})
			return
		}
		// API identity is the only resource-level attribute here. Routes,
		// stage and mapping are compared by the HTTP planner.
	}
	if service.Resources.Role != nil {
		spec := service.Resources.Role.Resource
		identity := ResourceIdentity{Type: "IAM role", Name: service.ResourceName(spec.Name)}
		if spec.Ref == "" {
			state, ok := observed[identity.Name]
			if !ok || !state.Exists {
				changes = append(changes, Change{Resource: identity, Action: Create})
			} else if state.ManagedBy != config.ManagedBy {
				changes = append(changes, Change{Resource: identity, Action: Conflict})
			} else {
				diffs := roleDifferences(*service.Resources.Role, service.Resources.Policies, state)
				if len(diffs) > 0 {
					changes = append(changes, Change{Resource: identity, Action: Update, Diffs: diffs})
				}
			}
		} else {
			warnings = append(warnings, Warning{Resource: &identity, Code: "external-reference", Message: "resource is managed outside draft-deploy"})
		}
	}
	for key := range service.Resources.Queues {
		identity := ResourceIdentity{Type: "SQS queue", Name: service.ResourceName(key)}
		warnings = append(warnings, Warning{Resource: &identity, Code: "terraform-owned", Message: "SQS queue and DLQ are managed by Terraform; draft-deploy only consumes their ARN"})
	}
	if service.Resources.HTTPAPI != nil {
		add("HTTP API", service.Resources.HTTPAPI.Name, *service.Resources.HTTPAPI)
	}
	return changes, warnings, nil
}

func roleDifferences(role config.RoleConfig, policies map[string]config.PolicyConfig, observed ResourceObservation) []Difference {
	var diffs []Difference
	if !reflect.DeepEqual(observed.Trust, role.TrustServices) {
		diffs = append(diffs, Difference{Field: "trustServices", Observed: observed.Trust, Desired: role.TrustServices})
	}
	for _, name := range role.PolicyNames {
		desired := policies[name].Document
		if !equalJSON(observed.Policies[name], desired) {
			diffs = append(diffs, Difference{Field: "policy." + name, Observed: observed.Policies[name], Desired: desired})
		}
	}
	return diffs
}

func equalJSON(a, b any) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}
