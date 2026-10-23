package config

import (
	"fmt"
	"regexp"
	"slices"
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
	if s.LogRetention != 0 && !slices.Contains(logRetentionDays, s.LogRetention) {
		return fmt.Errorf("logRetentionDays %d is not a CloudWatch Logs retention; use one of %v", s.LogRetention, logRetentionDays)
	}
	for key, fn := range s.Functions {
		if fn.LogRetention != nil && !slices.Contains(logRetentionDays, *fn.LogRetention) {
			return fmt.Errorf("function %q: logRetentionDays %d is not a CloudWatch Logs retention; use one of %v", key, *fn.LogRetention, logRetentionDays)
		}
	}
	if s.Resources == nil {
		return nil
	}
	if s.Resources.Role != nil {
		if err := validateResource("role", s.Resources.Role.Resource); err != nil {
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

func validateResource(kind string, r ResourceSpec) error {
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
	return fmt.Sprintf("arn:aws:iam::%s:role/%s", account, s.ResourceName(spec.Name)), nil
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
