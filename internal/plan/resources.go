package plan

import "github.com/Drafteame/draft-deploy/internal/config"

type ResourceObservation struct {
	Exists          bool
	ManagedBy, Name string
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
		changes = append(changes, Change{Resource: identity, Action: Update})
	}
	if service.Resources.Role != nil {
		add("IAM role", service.Resources.Role.Resource.Name, service.Resources.Role.Resource)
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
