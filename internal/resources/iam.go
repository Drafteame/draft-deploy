package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/config"
)

var ErrNotFound = errors.New("resource not found")

type Role struct {
	Name      string
	ARN       string
	ManagedBy string
	Trust     []string
	Policies  map[string]map[string]any
}

type IAM interface {
	GetRole(context.Context, string) (Role, error)
	CreateRole(context.Context, string, []string, string, map[string]string) (Role, error)
	UpdateTrust(context.Context, string, []string) error
	PutPolicy(context.Context, string, string, map[string]any) error
}

// TrustReader is implemented by clients that read a role's trust with iam:GetRole alone.
type TrustReader interface {
	RoleTrust(context.Context, string) ([]string, error)
}

// RoleName returns the name of a role given as a name or as an ARN (with or without a path).
func RoleName(role string) string {
	if i := strings.LastIndex(role, "/"); i >= 0 {
		return role[i+1:]
	}
	return role
}

// LookupTrust returns the service principals a role trusts. It is ErrNotFound when the role does not exist. A client
// that implements TrustReader answers with iam:GetRole alone; any other client reads the whole role.
func LookupTrust(ctx context.Context, client IAM, name string) ([]string, error) {
	if t, ok := client.(TrustReader); ok {
		return t.RoleTrust(ctx, RoleName(name))
	}
	role, err := client.GetRole(ctx, RoleName(name))
	if err != nil {
		return nil, err
	}
	return role.Trust, nil
}

// checkExternalRole reads an external role and refuses it when it does not exist or does not trust
// lambda.amazonaws.com. Nothing is written.
func checkExternalRole(ctx context.Context, client IAM, ref string) error {
	trust, err := LookupTrust(ctx, client, ref)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("external role %q does not exist", ref)
	}
	if err != nil {
		return fmt.Errorf("reading external role %q: %w", ref, err)
	}
	if !slices.Contains(trust, "lambda.amazonaws.com") {
		return fmt.Errorf("external role %q does not trust lambda.amazonaws.com", ref)
	}
	return nil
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
// An external ref is never written: it must exist and trust lambda.amazonaws.com, and that is all it is checked for.
func EnsureRole(ctx context.Context, client IAM, service, stage string, spec config.ResourceSpec, trust []string, policies map[string]config.PolicyConfig) (RoleResult, error) {
	if spec.Ref != "" {
		if err := checkExternalRole(ctx, client, spec.Ref); err != nil {
			return RoleResult{}, err
		}
		return RoleResult{Role: Role{Name: spec.Ref, ARN: spec.Ref}}, nil
	}
	name := service + "-" + stage + "-" + spec.Name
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
