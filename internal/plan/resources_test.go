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

const (
	liveRoleName = "LiveStatsLambdaRole-dev"
	xrayARN      = "arn:aws:iam::aws:policy/AWSXrayWriteOnlyAccess"
	vpcARN       = "arn:aws:iam::aws:policy/service-role/AWSLambdaVPCAccessExecutionRole"
)

func liveService() (*config.ServiceConfig, map[string]any) {
	document := map[string]any{"Statement": []any{"read"}}
	return &config.ServiceConfig{Name: "livestats", Stage: "dev", Resources: &config.ResourcesConfig{
		Role: &config.RoleConfig{
			Resource:      config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "execution", RoleName: liveRoleName, ManagedPolicyArns: []string{xrayARN, vpcARN}},
			TrustServices: []string{"lambda.amazonaws.com"}, PolicyNames: []string{"runtime"},
		},
		Policies: map[string]config.PolicyConfig{"runtime": {Document: document}},
	}}, document
}

func TestResourceChangesShowNoDiffForAnAdoptedRoleObservedByItsExactName(t *testing.T) {
	s, document := liveService()
	observed := map[string]ResourceObservation{liveRoleName: {Exists: true, ManagedBy: config.ManagedBy, Name: liveRoleName,
		Trust: []string{"lambda.amazonaws.com"}, Policies: map[string]map[string]any{"runtime": document}, ManagedPolicies: []string{vpcARN, xrayARN}}}
	changes, warnings, err := ResourceChanges(s, observed)
	if err != nil || len(changes) != 0 || len(warnings) != 0 {
		t.Fatalf("changes=%v warnings=%v err=%v", changes, warnings, err)
	}
	// Observed under the old name it would not be found: the plan reads the exact name only.
	changes, _, _ = ResourceChanges(s, map[string]ResourceObservation{"livestats-dev-execution": observed[liveRoleName]})
	if len(changes) != 1 || changes[0].Action != Create || changes[0].Resource.Name != liveRoleName {
		t.Fatalf("changes=%v", changes)
	}
}

func TestResourceChangesUntaggedRoleWithAnExactNameIsAConflict(t *testing.T) {
	s, _ := liveService()
	changes, _, err := ResourceChanges(s, map[string]ResourceObservation{liveRoleName: {Exists: true, ManagedBy: ""}})
	if err != nil || len(changes) != 1 || changes[0].Action != Conflict {
		t.Fatalf("changes=%v err=%v", changes, err)
	}
}

func TestResourceChangesMissingManagedPolicyIsAnUpdateAndAnExtraOneOnlyAWarning(t *testing.T) {
	s, document := liveService()
	base := ResourceObservation{Exists: true, ManagedBy: config.ManagedBy, Trust: []string{"lambda.amazonaws.com"}, Policies: map[string]map[string]any{"runtime": document}}
	missing := base
	missing.ManagedPolicies = []string{xrayARN}
	changes, _, err := ResourceChanges(s, map[string]ResourceObservation{liveRoleName: missing})
	if err != nil || len(changes) != 1 || changes[0].Action != Update || len(changes[0].Diffs) != 1 || changes[0].Diffs[0].Field != "managedPolicyArns" {
		t.Fatalf("changes=%v err=%v", changes, err)
	}
	extra := base
	extra.ManagedPolicies = []string{xrayARN, vpcARN, "arn:aws:iam::aws:policy/AmazonS3ReadOnlyAccess"}
	changes, warnings, err := ResourceChanges(s, map[string]ResourceObservation{liveRoleName: extra})
	if err != nil || len(changes) != 0 || len(warnings) != 1 || warnings[0].Code != "undeclared-managed-policy" {
		t.Fatalf("changes=%v warnings=%v err=%v", changes, warnings, err)
	}
}
