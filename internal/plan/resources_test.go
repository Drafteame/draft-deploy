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
