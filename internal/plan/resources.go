package plan

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type ResourceObservation struct {
	Exists          bool
	ManagedBy, Name string
	Trust           []string
	Policies        map[string]map[string]any
	// ManagedPolicies are the ARNs attached to the role.
	ManagedPolicies []string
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
		identity := resourceIdentity(service, kind, key, spec)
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
		identity := resourceIdentity(service, "IAM role", spec.Name, spec)
		if spec.Ref == "" {
			identity.Name = spec.PhysicalRoleName(service.Name, service.Stage)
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
				for _, name := range undeclaredPolicies(*service.Resources.Role, state) {
					warnings = append(warnings, Warning{Resource: &identity, Code: "undeclared-inline-policy", Message: fmt.Sprintf("inline policy %q is present but not declared by the role", name)})
				}
				for _, arn := range undeclaredManagedPolicies(spec, state) {
					warnings = append(warnings, Warning{Resource: &identity, Code: "undeclared-managed-policy", Message: fmt.Sprintf("managed policy %q is attached but not declared by the role; it is detached only with --allow-iam-removal", arn)})
				}
			}
		} else {
			warnings = append(warnings, Warning{Resource: &identity, Code: "external-reference", Message: "resource is managed outside draft-deploy"})
		}
	}
	queueKeys := make([]string, 0, len(service.Resources.Queues))
	for key := range service.Resources.Queues {
		queueKeys = append(queueKeys, key)
	}
	sort.Strings(queueKeys)
	for _, key := range queueKeys {
		spec := service.Resources.Queues[key].Resource
		identity := resourceIdentity(service, "SQS queue", key, spec)
		warnings = append(warnings, Warning{Resource: &identity, Code: "terraform-owned", Message: "SQS queue and DLQ are managed by Terraform; draft-deploy only consumes their ARN"})
	}
	if service.Resources.HTTPAPI != nil {
		add("HTTP API", service.Resources.HTTPAPI.Name, *service.Resources.HTTPAPI)
	}
	return changes, warnings, nil
}

func roleDifferences(role config.RoleConfig, policies map[string]config.PolicyConfig, observed ResourceObservation) []Difference {
	var diffs []Difference
	if !sameStringSet(observed.Trust, role.TrustServices) {
		diffs = append(diffs, Difference{Field: "trustServices", Observed: observed.Trust, Desired: role.TrustServices})
	}
	for _, name := range role.PolicyNames {
		desired := policies[name].Document
		if !equalJSON(observed.Policies[name], desired) {
			diffs = append(diffs, Difference{Field: "policy." + name, Observed: observed.Policies[name], Desired: desired})
		}
	}
	if missing := missingManagedPolicies(role.Resource, observed); len(missing) > 0 {
		diffs = append(diffs, Difference{Field: "managedPolicyArns", Observed: observed.ManagedPolicies, Desired: role.Resource.ManagedPolicyArns})
	}
	return diffs
}

// missingManagedPolicies are the declared ARNs the role does not have attached.
func missingManagedPolicies(spec config.ResourceSpec, observed ResourceObservation) []string {
	attached := make(map[string]struct{}, len(observed.ManagedPolicies))
	for _, arn := range observed.ManagedPolicies {
		attached[arn] = struct{}{}
	}
	var missing []string
	for _, arn := range spec.ManagedPolicyArns {
		if _, ok := attached[arn]; !ok {
			missing = append(missing, arn)
		}
	}
	return missing
}

// undeclaredManagedPolicies are attached ARNs the spec does not list.
func undeclaredManagedPolicies(spec config.ResourceSpec, observed ResourceObservation) []string {
	declared := make(map[string]struct{}, len(spec.ManagedPolicyArns))
	for _, arn := range spec.ManagedPolicyArns {
		declared[arn] = struct{}{}
	}
	var extra []string
	for _, arn := range observed.ManagedPolicies {
		if _, ok := declared[arn]; !ok {
			extra = append(extra, arn)
		}
	}
	sort.Strings(extra)
	return extra
}

func resourceIdentity(service *config.ServiceConfig, kind, key string, spec config.ResourceSpec) ResourceIdentity {
	name := service.ResourceName(key)
	if spec.Ref != "" {
		name = spec.Ref
	}
	return ResourceIdentity{Type: kind, Name: name}
}

func undeclaredPolicies(role config.RoleConfig, observed ResourceObservation) []string {
	declared := make(map[string]struct{}, len(role.PolicyNames))
	for _, name := range role.PolicyNames {
		declared[name] = struct{}{}
	}
	var extra []string
	for name := range observed.Policies {
		if _, ok := declared[name]; !ok {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	return extra
}

func sameStringSet(a, b []string) bool {
	left := make(map[string]struct{}, len(a))
	for _, value := range a {
		left[value] = struct{}{}
	}
	right := make(map[string]struct{}, len(b))
	for _, value := range b {
		right[value] = struct{}{}
	}
	if len(left) != len(right) {
		return false
	}
	for value := range left {
		if _, ok := right[value]; !ok {
			return false
		}
	}
	return true
}

func equalJSON(a, b any) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}
