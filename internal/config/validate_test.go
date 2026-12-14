package config

import (
	"strings"
	"testing"
)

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

func TestValidateSecretsFileStaysInsideTheService(t *testing.T) {
	for file, valid := range map[string]bool{
		"":                  true,
		"secrets/dev.ejson": true,
		"config/dev.ejson":  true,
		"/etc/dev.ejson":    false,
		"../dev.ejson":      false,
		"secrets/../../x":   false,
	} {
		s := &ServiceConfig{Name: "orders", Stage: "dev", Secrets: &SecretsConfig{File: file}}
		if err := s.Validate(); (err == nil) != valid {
			t.Errorf("Validate() with secrets.file %q = %v, want valid=%t", file, err, valid)
		}
	}
}

func TestLogRetentionDays(t *testing.T) {
	thirty := 30
	s := &ServiceConfig{Name: "orders", Stage: "dev", Alias: "live", Functions: map[string]FunctionConfig{
		"consume": {},
		"report":  {LogRetention: &thirty},
	}}
	if got := resolvedRetention(t, s, "consume"); got != 0 {
		t.Fatalf("unset retention = %d, want 0", got)
	}

	s.LogRetention = 1
	if got := resolvedRetention(t, s, "consume"); got != 1 {
		t.Fatalf("service retention = %d, want 1", got)
	}
	if got := resolvedRetention(t, s, "report"); got != 30 {
		t.Fatalf("function override = %d, want 30", got)
	}
}

func TestParseReadsLogRetentionDays(t *testing.T) {
	cfg, err := Parse([]byte(`{"name":"orders","stage":"dev","alias":"live","logRetentionDays":1,"functions":{"consume":{"logRetentionDays":null},"report":{"logRetentionDays":30}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := resolvedRetention(t, cfg, "consume"); got != 1 {
		t.Fatalf("service retention = %d, want 1", got)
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

func TestValidateRejectsAReservedConcurrencyBelowOne(t *testing.T) {
	zero, neg, one, many := 0, -3, 1, 12
	for name, c := range map[string]*int{"zero": &zero, "negative": &neg} {
		t.Run(name, func(t *testing.T) {
			s := &ServiceConfig{Name: "orders", Stage: "prod", Functions: map[string]FunctionConfig{"worker": {Concurrency: c}}}
			err := s.Validate()
			if err == nil {
				t.Fatal("a reserved concurrency below 1 was accepted")
			}
			for _, want := range []string{`"worker"`, `stage "prod"`, "leave concurrency out"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %q, want it to contain %q", err, want)
				}
			}
		})
	}
	for name, c := range map[string]*int{"none": nil, "one": &one, "many": &many} {
		t.Run("accepts "+name, func(t *testing.T) {
			s := &ServiceConfig{Name: "orders", Stage: "dev", Functions: map[string]FunctionConfig{"worker": {Concurrency: c}}}
			if err := s.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The first function in alphabetical order is named, so the message does not change from one run to the next.
func TestValidateNamesTheFirstFunctionWithABadConcurrency(t *testing.T) {
	zero := 0
	s := &ServiceConfig{Name: "orders", Stage: "dev", Functions: map[string]FunctionConfig{"b": {Concurrency: &zero}, "a": {Concurrency: &zero}}}
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), `"a"`) {
		t.Fatalf("err = %v", err)
	}
}

// A function the stage disables is never deployed, so its reservation is never sent.
func TestValidateIgnoresTheConcurrencyOfAFunctionDisabledForTheStage(t *testing.T) {
	zero := 0
	s := &ServiceConfig{Name: "orders", Stage: "dev", Functions: map[string]FunctionConfig{
		"worker": {Concurrency: &zero, Enabled: map[string]bool{"dev": false}},
	}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
}
