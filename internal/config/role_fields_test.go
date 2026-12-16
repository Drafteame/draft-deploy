package config

import "testing"

func roleService(spec ResourceSpec) *ServiceConfig {
	return &ServiceConfig{Name: "orders", Stage: "dev", Resources: &ResourcesConfig{Role: &RoleConfig{Resource: spec}}}
}

func TestRoleNameAndManagedPolicyArnsValidation(t *testing.T) {
	ok := ResourceSpec{ManagedBy: ManagedBy, Name: "execution", RoleName: "LiveStatsLambdaRole-dev",
		ManagedPolicyArns: []string{"arn:aws:iam::aws:policy/AWSXrayWriteOnlyAccess", "arn:aws:iam::aws:policy/service-role/AWSLambdaVPCAccessExecutionRole"}}
	if err := validateRoleFields(ok); err != nil {
		t.Fatal(err)
	}
	cases := map[string]ResourceSpec{
		"bad name":      {RoleName: "has space"},
		"too long":      {RoleName: string(make([]byte, 65))},
		"bad arn":       {ManagedPolicyArns: []string{"AWSXrayWriteOnlyAccess"}},
		"duplicate arn": {ManagedPolicyArns: []string{"arn:aws:iam::aws:policy/A", "arn:aws:iam::aws:policy/A"}},
	}
	for name, spec := range cases {
		if validateRoleFields(spec) == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if validateResource("queue x", ResourceSpec{ManagedBy: ManagedBy, Name: "q", RoleName: "r"}) == nil {
		t.Error("roleName on a non-role resource must be rejected")
	}
	if validateResource("role", ResourceSpec{Ref: "arn:aws:iam::1:role/r", RoleName: "r"}) == nil {
		t.Error("roleName on an external ref must be rejected")
	}
}

func TestEffectiveRoleUsesTheExactRoleName(t *testing.T) {
	s := roleService(ResourceSpec{ManagedBy: ManagedBy, Name: "execution", RoleName: "LiveStatsLambdaRole-dev"})
	if got, _ := s.EffectiveRole("123456789012"); got != "arn:aws:iam::123456789012:role/LiveStatsLambdaRole-dev" {
		t.Fatalf("got %q", got)
	}
	s = roleService(ResourceSpec{ManagedBy: ManagedBy, Name: "execution"})
	if got, _ := s.EffectiveRole("123456789012"); got != "arn:aws:iam::123456789012:role/orders-dev-execution" {
		t.Fatalf("got %q", got)
	}
}
