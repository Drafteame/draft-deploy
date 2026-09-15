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
		{"different role", RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-old"}, true},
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

func TestRoleCompatibilityErrorIncludesVersionsAndRoles(t *testing.T) {
	err := CheckRoleCompatibility(config.ResolvedFunction{AWSName: "svc-dev-worker", Alias: "live", Role: "role-new"}, RoleObservation{Exists: true, AliasExists: true, LiveVersion: "4", CurrentRole: "role-old"})
	if err == nil || err.Error() != "svc-dev-worker: execution role change is not supported during gradual rollout\nAlias: live → version 4\nCurrent: role-old\nDesired: role-new" {
		t.Fatalf("unexpected error: %v", err)
	}
}
