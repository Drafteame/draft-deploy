package config

import "testing"

func TestValidateResourceOwnershipAndStableNames(t *testing.T) {
	s := &ServiceConfig{Name: "orders", Stage: "dev", Resources: &ResourcesConfig{
		Role: &RoleConfig{Resource: ResourceSpec{ManagedBy: ManagedBy, Name: "execution"}},
		Queues: map[string]QueueConfig{
			"events-dlq": {Resource: ResourceSpec{Ref: "arn:aws:sqs:queue/dlq"}},
			"events":     {Resource: ResourceSpec{Ref: "arn:aws:sqs:queue/events"}, DeadLetterQueue: "events-dlq"},
		},
		HTTPAPI: &ResourceSpec{ManagedBy: ManagedBy, Name: "http"},
	}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := s.ResourceName("events"); got != "orders-dev-events" {
		t.Fatalf("stable resource name = %q", got)
	}
}

func TestValidateRejectsAmbiguousOrDangerousDeclarations(t *testing.T) {
	for name, resource := range map[string]ResourceSpec{
		"both ownership modes": {ManagedBy: ManagedBy, Name: "x", Ref: "arn:x"},
		"unknown owner":        {ManagedBy: "terraform", Name: "x"},
		"replacement":          {ManagedBy: ManagedBy, Name: "x", ReplaceOnChange: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := &ServiceConfig{Name: "orders", Stage: "dev", Resources: &ResourcesConfig{HTTPAPI: &resource}}
			if err := s.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestValidateRejectsMissingDLQ(t *testing.T) {
	s := &ServiceConfig{Name: "orders", Stage: "dev", Resources: &ResourcesConfig{Queues: map[string]QueueConfig{
		"events": {Resource: ResourceSpec{ManagedBy: ManagedBy, Name: "events"}, DeadLetterQueue: "missing"},
	}}}
	if err := s.Validate(); err == nil {
		t.Fatal("expected missing DLQ error")
	}
}

func TestQueueARNUsesInfrastructureReference(t *testing.T) {
	s := &ServiceConfig{Name: "orders", Stage: "dev", Resources: &ResourcesConfig{Queues: map[string]QueueConfig{
		"events": {Resource: ResourceSpec{Ref: "arn:aws:sqs:us-east-2:123:events"}},
	}}}
	if got, err := s.QueueARN("events"); err != nil || got == "" {
		t.Fatalf("queue ARN = %q, err=%v", got, err)
	}
}

func TestValidateRejectsDraftDeployQueueOwnership(t *testing.T) {
	s := &ServiceConfig{Name: "orders", Stage: "dev", Resources: &ResourcesConfig{Queues: map[string]QueueConfig{
		"events": {Resource: ResourceSpec{ManagedBy: ManagedBy, Name: "events"}},
	}}}
	if err := s.Validate(); err == nil {
		t.Fatal("expected Terraform ownership error")
	}
}

func TestResolveFunctionResolvesExternalQueueARN(t *testing.T) {
	s := &ServiceConfig{Name: "orders", Stage: "dev", Alias: "live", Resources: &ResourcesConfig{Queues: map[string]QueueConfig{
		"events": {Resource: ResourceSpec{Ref: "arn:aws:sqs:us-east-2:123:events"}},
	}}, Functions: map[string]FunctionConfig{"consume": {Events: []map[string]any{{"sqs": map[string]any{"queue": "events"}}}}}}
	got, err := s.ResolveFunction("consume")
	if err != nil {
		t.Fatal(err)
	}
	if got.Events[0]["sqs"].(map[string]any)["arn"] != "arn:aws:sqs:us-east-2:123:events" {
		t.Fatalf("events=%v", got.Events)
	}
}

func TestEnvironmentsShareMapsWithResolveFunction(t *testing.T) {
	s := &ServiceConfig{Name: "orders", Stage: "dev", Alias: "live",
		Environment: map[string]string{"DD_API_KEY": "ssm:/dd"},
		Functions:   map[string]FunctionConfig{"consume": {Environment: map[string]string{"DB_PASS": "ssm:/db"}}},
	}
	for _, env := range s.Environments() {
		for k := range env {
			env[k] = "resolved"
		}
	}
	got, err := s.ResolveFunction("consume")
	if err != nil {
		t.Fatal(err)
	}
	if got.Environment["DD_API_KEY"] != "resolved" || got.Environment["DB_PASS"] != "resolved" {
		t.Fatalf("environment=%v", got.Environment)
	}
}

func TestEnvironmentsLimitsToSelectedFunctions(t *testing.T) {
	s := &ServiceConfig{
		Environment: map[string]string{"DD_API_KEY": "ssm:/dd"},
		Functions: map[string]FunctionConfig{
			"consume": {Environment: map[string]string{"DB_PASS": "ssm:/db"}},
			"refresh": {Environment: map[string]string{"TOKEN": "ssm:/token"}},
		},
	}

	selected := s.Environments("consume")
	if len(selected) != 2 || selected[0]["DD_API_KEY"] != "ssm:/dd" || selected[1]["DB_PASS"] != "ssm:/db" {
		t.Fatalf("Environments(consume) = %v, want service and consume environments", selected)
	}
	if all := s.Environments(); len(all) != 3 {
		t.Fatalf("Environments() = %v, want service and every function environment", all)
	}
}

func TestEffectiveRoleUsesStableOwnedARNWithoutAWS(t *testing.T) {
	s := &ServiceConfig{Name: "orders", Stage: "dev", Resources: &ResourcesConfig{Role: &RoleConfig{Resource: ResourceSpec{ManagedBy: ManagedBy, Name: "execution"}}}}
	got, err := s.EffectiveRole("123456789012")
	if err != nil || got != "arn:aws:iam::123456789012:role/orders-dev-execution" {
		t.Fatalf("role=%q err=%v", got, err)
	}
}

func TestLogRetentionDays(t *testing.T) {
	thirty, two := 30, 2
	s := &ServiceConfig{Name: "orders", Stage: "dev", Alias: "live", Functions: map[string]FunctionConfig{
		"consume": {},
		"report":  {LogRetention: &thirty},
	}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := resolvedRetention(t, s, "consume"); got != DefaultLogRetentionDays {
		t.Fatalf("unset retention = %d, want the %d-day default", got, DefaultLogRetentionDays)
	}

	s.LogRetention = 14
	if got := resolvedRetention(t, s, "consume"); got != 14 {
		t.Fatalf("service retention = %d, want 14", got)
	}
	if got := resolvedRetention(t, s, "report"); got != 30 {
		t.Fatalf("function override = %d, want 30", got)
	}

	for _, days := range []int{2, -1, 4000} {
		s.LogRetention = days
		if err := s.Validate(); err == nil {
			t.Errorf("Validate() with service logRetentionDays %d should fail", days)
		}
	}

	s.LogRetention = 0
	s.Functions["report"] = FunctionConfig{LogRetention: &two}
	if err := s.Validate(); err == nil {
		t.Error("Validate() with function logRetentionDays 2 should fail")
	}
}

func TestParseReadsLogRetentionDays(t *testing.T) {
	cfg, err := Parse([]byte(`{"name":"orders","stage":"dev","alias":"live","logRetentionDays":14,"functions":{"consume":{},"report":{"logRetentionDays":30}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := resolvedRetention(t, cfg, "consume"); got != 14 {
		t.Fatalf("service retention = %d, want 14", got)
	}
	if got := resolvedRetention(t, cfg, "report"); got != 30 {
		t.Fatalf("function retention = %d, want 30", got)
	}
}

func resolvedRetention(t *testing.T, s *ServiceConfig, key string) int {
	t.Helper()
	fn, err := s.ResolveFunction(key)
	if err != nil {
		t.Fatal(err)
	}
	return fn.LogRetentionDays
}
