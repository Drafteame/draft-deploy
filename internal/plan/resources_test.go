package plan

import (
	"github.com/Drafteame/draft-deploy/internal/config"
	"testing"
)

func TestResourceChangesKeepsExternalQueuesOutOfActions(t *testing.T) {
	s := &config.ServiceConfig{Name: "orders", Stage: "dev", Resources: &config.ResourcesConfig{
		Role:   &config.RoleConfig{Resource: config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "execution"}},
		Queues: map[string]config.QueueConfig{"events": {Resource: config.ResourceSpec{Ref: "arn:aws:sqs:queue"}}},
	}}
	changes, warnings, err := ResourceChanges(s, nil)
	if err != nil || len(changes) != 1 || changes[0].Action != Create || len(warnings) != 1 {
		t.Fatalf("changes=%v warnings=%v err=%v", changes, warnings, err)
	}
}

func TestResourceChangesOnlyUpdatesChangedRoleFields(t *testing.T) {
	document := map[string]any{"Statement": []any{"read"}}
	s := &config.ServiceConfig{Name: "orders", Stage: "dev", Resources: &config.ResourcesConfig{
		Role:     &config.RoleConfig{Resource: config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "execution"}, TrustServices: []string{"lambda.amazonaws.com"}, PolicyNames: []string{"runtime"}},
		Policies: map[string]config.PolicyConfig{"runtime": {Document: document}},
	}}
	observed := map[string]ResourceObservation{"orders-dev-execution": {Exists: true, ManagedBy: config.ManagedBy, Trust: []string{"lambda.amazonaws.com"}, Policies: map[string]map[string]any{"runtime": document}}}
	changes, _, err := ResourceChanges(s, observed)
	if err != nil || len(changes) != 0 {
		t.Fatalf("changes=%v err=%v", changes, err)
	}
	observed["orders-dev-execution"] = ResourceObservation{Exists: true, ManagedBy: config.ManagedBy, Trust: []string{"events.amazonaws.com"}, Policies: observed["orders-dev-execution"].Policies}
	changes, _, err = ResourceChanges(s, observed)
	if err != nil || len(changes) != 1 || changes[0].Action != Update || len(changes[0].Diffs) != 1 {
		t.Fatalf("changes=%v err=%v", changes, err)
	}
}

func TestResourceChangesWarnsAboutUndeclaredPoliciesAndUsesExternalRefs(t *testing.T) {
	s := &config.ServiceConfig{Name: "orders", Stage: "dev", Resources: &config.ResourcesConfig{
		Role:     &config.RoleConfig{Resource: config.ResourceSpec{Ref: "arn:aws:iam::123456789012:role/platform-test"}, PolicyNames: []string{"runtime"}},
		Policies: map[string]config.PolicyConfig{"runtime": {Document: map[string]any{"Statement": []any{}}}},
		Queues:   map[string]config.QueueConfig{"events": {Resource: config.ResourceSpec{Ref: "arn:aws:sqs:us-east-1:123456789012:events"}}},
		HTTPAPI:  &config.ResourceSpec{Ref: "api-123"},
	}}
	changes, warnings, err := ResourceChanges(s, nil)
	if err != nil || len(changes) != 0 || len(warnings) != 3 {
		t.Fatalf("changes=%v warnings=%v err=%v", changes, warnings, err)
	}
	if warnings[0].Resource.Name != "arn:aws:iam::123456789012:role/platform-test" || warnings[1].Resource.Name != "arn:aws:sqs:us-east-1:123456789012:events" || warnings[2].Resource.Name != "api-123" {
		t.Fatalf("warnings=%v", warnings)
	}
}

func TestResourceChangesWarnsForUndeclaredPoliciesInOrder(t *testing.T) {
	s := &config.ServiceConfig{Name: "orders", Stage: "dev", Resources: &config.ResourcesConfig{
		Role:     &config.RoleConfig{Resource: config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "execution"}, PolicyNames: []string{"runtime"}},
		Policies: map[string]config.PolicyConfig{"runtime": {Document: map[string]any{"Statement": []any{}}}},
	}}
	observed := map[string]ResourceObservation{"orders-dev-execution": {Exists: true, ManagedBy: config.ManagedBy, Policies: map[string]map[string]any{"z-extra": {}, "a-extra": {}}}}
	_, warnings, err := ResourceChanges(s, observed)
	if err != nil || len(warnings) != 2 || warnings[0].Message != `inline policy "a-extra" is present but not declared by the role` || warnings[1].Message != `inline policy "z-extra" is present but not declared by the role` {
		t.Fatalf("warnings=%v err=%v", warnings, err)
	}
}

func TestRoleDifferencesTreatsTrustAsUnorderedSet(t *testing.T) {
	role := config.RoleConfig{TrustServices: []string{"lambda.amazonaws.com", "events.amazonaws.com"}}
	observed := ResourceObservation{Trust: []string{"events.amazonaws.com", "lambda.amazonaws.com"}}
	if got := roleDifferences(role, nil, observed); len(got) != 0 {
		t.Fatalf("differences=%v", got)
	}
}
