package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var stablePart = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// Validate checks only configuration invariants. It performs no AWS reads.
func (s *ServiceConfig) Validate() error {
	if s == nil {
		return fmt.Errorf("service config is nil")
	}
	if !stablePart.MatchString(s.Name) || !stablePart.MatchString(s.Stage) {
		return fmt.Errorf("service name and stage must be non-empty stable identifiers")
	}
	if s.Secrets != nil && s.Secrets.File != "" && !filepath.IsLocal(s.Secrets.File) {
		return fmt.Errorf("secrets.file %q must be a path inside the service directory", s.Secrets.File)
	}
	if err := s.Rollout.Validate(); err != nil {
		return err
	}
	if err := s.validateConcurrency(); err != nil {
		return err
	}
	if err := s.validateSourceDirs(); err != nil {
		return err
	}
	if s.Resources == nil {
		return nil
	}
	if s.Resources.Role != nil {
		if err := validateResource("role", s.Resources.Role.Resource); err != nil {
			return err
		}
		if err := validateRoleFields(s.Resources.Role.Resource); err != nil {
			return err
		}
		for _, service := range s.Resources.Role.TrustServices {
			if strings.TrimSpace(service) == "" {
				return fmt.Errorf("role trustServices cannot contain empty values")
			}
		}
		for _, policyName := range s.Resources.Role.PolicyNames {
			if _, ok := s.Resources.Policies[policyName]; !ok {
				return fmt.Errorf("role references missing policy %q", policyName)
			}
		}
	}
	for name, policy := range s.Resources.Policies {
		if strings.TrimSpace(name) == "" || len(policy.Document) == 0 {
			return fmt.Errorf("policy %q must have a document", name)
		}
	}
	for name, queue := range s.Resources.Queues {
		if queue.Resource.Ref == "" {
			return fmt.Errorf("queue %q must be an external Terraform reference", name)
		}
		if err := validateResource("queue "+name, queue.Resource); err != nil {
			return err
		}
		if queue.DeadLetterQueue != "" {
			if _, ok := s.Resources.Queues[queue.DeadLetterQueue]; !ok {
				return fmt.Errorf("queue %q references missing deadLetterQueue %q", name, queue.DeadLetterQueue)
			}
		}
	}
	if s.Resources.HTTPAPI != nil {
		if err := validateResource("httpApi", *s.Resources.HTTPAPI); err != nil {
			return err
		}
	}
	return nil
}

var (
	roleNamePattern   = regexp.MustCompile(`^[\w+=,.@-]{1,64}$`)
	managedARNPattern = regexp.MustCompile(`^arn:aws[a-z-]*:iam::(aws|\d{12}):policy/.+$`)
)

func validateRoleFields(r ResourceSpec) error {
	if r.RoleName != "" && !roleNamePattern.MatchString(r.RoleName) {
		return fmt.Errorf("role roleName %q is not a valid IAM role name", r.RoleName)
	}
	seen := map[string]struct{}{}
	for _, arn := range r.ManagedPolicyArns {
		if !managedARNPattern.MatchString(arn) {
			return fmt.Errorf("role managedPolicyArns has an invalid policy ARN %q", arn)
		}
		if _, dup := seen[arn]; dup {
			return fmt.Errorf("role managedPolicyArns lists %q twice", arn)
		}
		seen[arn] = struct{}{}
	}
	return nil
}

func validateResource(kind string, r ResourceSpec) error {
	if kind != "role" && (r.RoleName != "" || len(r.ManagedPolicyArns) > 0) {
		return fmt.Errorf("%s cannot declare roleName or managedPolicyArns (role only)", kind)
	}
	if r.Ref != "" && (r.RoleName != "" || len(r.ManagedPolicyArns) > 0) {
		return fmt.Errorf("%s external reference cannot also declare roleName or managedPolicyArns", kind)
	}
	managed := r.ManagedBy != ""
	external := r.Ref != ""
	if managed == external {
		return fmt.Errorf("%s must declare exactly one of managedBy or ref", kind)
	}
	if managed {
		if r.ManagedBy != ManagedBy {
			return fmt.Errorf("%s has unsupported managedBy %q", kind, r.ManagedBy)
		}
		if r.Name == "" {
			return fmt.Errorf("%s managed by %s requires name", kind, ManagedBy)
		}
		if !stablePart.MatchString(r.Name) {
			return fmt.Errorf("%s name %q is not a stable identifier", kind, r.Name)
		}
	} else if r.Name != "" {
		return fmt.Errorf("%s external reference cannot also declare name", kind)
	}
	if r.ReplaceOnChange {
		return fmt.Errorf("%s declares replaceOnChange, but replacement is unsupported", kind)
	}
	return nil
}

func (s *ServiceConfig) ResourceName(name string) string {
	return fmt.Sprintf("%s-%s-%s", s.Name, s.Stage, name)
}

// EffectiveRole returns the configured ARN or the stable ARN draft-deploy
// will reconcile. It performs no AWS reads or writes and is safe for plan.
func (s *ServiceConfig) EffectiveRole(account string) (string, error) {
	if s.Role != "" {
		return s.Role, nil
	}
	if s.Resources == nil || s.Resources.Role == nil {
		return "", fmt.Errorf("service role is required")
	}
	spec := s.Resources.Role.Resource
	if spec.Ref != "" {
		return spec.Ref, nil
	}
	return fmt.Sprintf("arn:aws:iam::%s:role/%s", account, spec.PhysicalRoleName(s.Name, s.Stage)), nil
}

// QueueARN resolves only queues provisioned outside draft-deploy. Queue
// creation remains an infrastructure concern; consumers need its ARN here.
func (s *ServiceConfig) QueueARN(name string) (string, error) {
	if s == nil || s.Resources == nil {
		return "", fmt.Errorf("queue %q is not declared", name)
	}
	queue, ok := s.Resources.Queues[name]
	if !ok || queue.Resource.Ref == "" {
		return "", fmt.Errorf("queue %q must reference an external ARN", name)
	}
	return queue.Resource.Ref, nil
}

// validateConcurrency refuses a reserved concurrency below 1 (DEV-953). In Lambda a reservation of 0 throttles the
// function: no invocation runs. "No reservation in this stage" is written by leaving concurrency out, and then the
// deploy removes the reservation the function has. A function that must be stopped on purpose is a decision to make
// with Lambda directly, not through the PKL.
func (s *ServiceConfig) validateConcurrency() error {
	keys := make([]string, 0, len(s.Functions))
	for key := range s.Functions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !s.Functions[key].enabledIn(s.Stage) {
			continue // not built, published or wired in this stage: its reservation is never sent
		}
		if c := s.Functions[key].Concurrency; c != nil && *c < 1 {
			return fmt.Errorf("function %q has concurrency %d in stage %q: a reserved concurrency below 1 is refused, "+
				"because 0 throttles the function and no invocation runs. To have no reservation in this stage, leave concurrency out "+
				"(the deploy removes a reservation the function has)", key, *c, s.Stage)
		}
	}
	return nil
}
