package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/config"
)

var ErrNotFound = errors.New("resource not found")

type Role struct {
	Name      string
	ARN       string
	ManagedBy string
	Trust     []string
	Policies  map[string]map[string]any
	// ManagedPolicies are the ARNs of the managed policies attached to the role.
	ManagedPolicies []string
}

type IAM interface {
	GetRole(context.Context, string) (Role, error)
	CreateRole(context.Context, string, []string, string, map[string]string) (Role, error)
	UpdateTrust(context.Context, string, []string) error
	PutPolicy(context.Context, string, string, map[string]any) error
	// AttachManagedPolicy attaches a managed policy ARN to the role (idempotent).
	AttachManagedPolicy(ctx context.Context, role, policyARN string) error
	// DetachManagedPolicy detaches a managed policy ARN from the role.
	DetachManagedPolicy(ctx context.Context, role, policyARN string) error
}

type RoleReadiness interface {
	WaitRole(context.Context, string) error
}

type RoleResult struct {
	Role    Role
	Created bool
	Updated bool
}

// EnsureRole changes only a role explicitly marked as draft-deploy-managed.
// External refs are returned without an AWS read or write. It is add-only for
// managed policies: nothing is detached.
func EnsureRole(ctx context.Context, client IAM, service, stage string, spec config.ResourceSpec, trust []string, policies map[string]config.PolicyConfig) (RoleResult, error) {
	return EnsureRoleDetaching(ctx, client, service, stage, spec, trust, policies, false)
}

// EnsureRoleDetaching is EnsureRole that, when detach is true (the deploy carries
// --allow-iam-removal), also detaches the managed policies of an existing role
// that spec.ManagedPolicyArns does not list.
//
// A role that exists and carries the managedBy=draft-deploy tag is adopted as is:
// it is never recreated or renamed, and only its trust, inline policies and
// managed policies are reconciled. A role without the tag is an error.
func EnsureRoleDetaching(ctx context.Context, client IAM, service, stage string, spec config.ResourceSpec, trust []string, policies map[string]config.PolicyConfig, detach bool) (RoleResult, error) {
	if spec.Ref != "" {
		return RoleResult{Role: Role{Name: spec.Ref, ARN: spec.Ref}}, nil
	}
	name := spec.PhysicalRoleName(service, stage)
	role, err := client.GetRole(ctx, name)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return RoleResult{}, fmt.Errorf("reading role %q: %w", name, err)
		}
		created, createErr := client.CreateRole(ctx, name, trust, config.ManagedBy, map[string]string{"service": service, "stage": stage})
		if createErr != nil {
			return RoleResult{}, fmt.Errorf("creating role %q: %w", name, createErr)
		}
		role = created
		if ready, ok := client.(RoleReadiness); ok {
			if err := ready.WaitRole(ctx, name); err != nil {
				return RoleResult{Role: role, Created: true}, fmt.Errorf("waiting for role %q propagation: %w", name, err)
			}
		}
		for policyName, policy := range policies {
			if err := client.PutPolicy(ctx, name, policyName, policy.Document); err != nil {
				return RoleResult{Role: role, Created: true}, fmt.Errorf("applying role policy %q: %w", policyName, err)
			}
		}
		for _, arn := range spec.ManagedPolicyArns {
			if err := client.AttachManagedPolicy(ctx, name, arn); err != nil {
				return RoleResult{Role: role, Created: true}, fmt.Errorf("attaching managed policy %q: %w", arn, err)
			}
		}
		return RoleResult{Role: role, Created: true}, nil
	}
	if role.ManagedBy != config.ManagedBy {
		return RoleResult{}, fmt.Errorf("role %q exists but is not managed by %s", name, config.ManagedBy)
	}
	result := RoleResult{Role: role}
	if !sameStrings(role.Trust, trust) {
		if err := client.UpdateTrust(ctx, name, trust); err != nil {
			return result, fmt.Errorf("updating trust for role %q: %w", name, err)
		}
		result.Updated = true
	}
	for policyName, policy := range policies {
		if existing, ok := role.Policies[policyName]; ok && equalJSON(existing, policy.Document) {
			continue
		}
		if err := client.PutPolicy(ctx, name, policyName, policy.Document); err != nil {
			return result, fmt.Errorf("updating role policy %q: %w", policyName, err)
		}
		result.Updated = true
	}
	attached := make(map[string]struct{}, len(role.ManagedPolicies))
	for _, arn := range role.ManagedPolicies {
		attached[arn] = struct{}{}
	}
	for _, arn := range spec.ManagedPolicyArns {
		if _, ok := attached[arn]; ok {
			continue
		}
		if err := client.AttachManagedPolicy(ctx, name, arn); err != nil {
			return result, fmt.Errorf("attaching managed policy %q: %w", arn, err)
		}
		result.Updated = true
	}
	if detach {
		declared := make(map[string]struct{}, len(spec.ManagedPolicyArns))
		for _, arn := range spec.ManagedPolicyArns {
			declared[arn] = struct{}{}
		}
		for _, arn := range role.ManagedPolicies {
			if _, ok := declared[arn]; ok {
				continue
			}
			if err := client.DetachManagedPolicy(ctx, name, arn); err != nil {
				return result, fmt.Errorf("detaching managed policy %q: %w", arn, err)
			}
			result.Updated = true
		}
	}
	return result, nil
}

func equalJSON(a, b map[string]any) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}

func sameStrings(a, b []string) bool {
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
