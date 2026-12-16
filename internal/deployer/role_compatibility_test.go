package deployer

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

func TestCheckRoleCompatibility(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "svc-dev-worker", Alias: "live", Role: "role-new"}
	tests := []struct {
		name string
		obs  RoleObservation
		err  bool
	}{
		{"new function", RoleObservation{}, false},
		{"missing alias", RoleObservation{Exists: true}, false},
		{"same role", RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-new"}, false},
		{"different role is verified, not refused here", RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-old"}, false},
		{"latest differs but live matches", RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-new"}, false},
		{"split alias", RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-new", SplitAlias: true}, true},
		{"missing live role", RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CheckRoleCompatibility(desired, tt.obs) != nil; got != tt.err {
				t.Fatalf("error = %t, want %t", got, tt.err)
			}
		})
	}
}

func TestRoleChangeOf(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "svc-dev-worker", Alias: "live", Role: "role-new"}
	if c, ok := RoleChangeOf(desired, RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-old"}); !ok || c.From != "role-old" || c.To != "role-new" {
		t.Fatalf("change = %+v, %t; want role-old -> role-new", c, ok)
	}
	if c, ok := RoleChangeOf(desired, RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-new"}); ok {
		t.Fatalf("same role reported as change: %+v", c)
	}
	if _, ok := RoleChangeOf(desired, RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-old", SplitAlias: true}); ok {
		t.Fatal("split alias reported as a role change")
	}
	if got := (RoleChange{From: "role-old", To: "role-new"}).String(); got != "execution role: role-old -> role-new" {
		t.Fatalf("String() = %q", got)
	}
}

func TestRoleCompatibilityErrorForSplitAlias(t *testing.T) {
	err := CheckRoleCompatibility(config.ResolvedFunction{AWSName: "svc-dev-worker", Alias: "live", Role: "role-new"}, RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-new", SplitAlias: true})
	if err == nil || err.Error() != "svc-dev-worker: alias live already splits traffic; gradual rollout is blocked" {
		t.Fatalf("unexpected error: %v", err)
	}
}
