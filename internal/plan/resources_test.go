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
