package deployer

import (
	"context"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/resources"
)

// fakeRoles answers GetRole from a map of role name to trust principals; a missing name is ErrNotFound.
type fakeRoles map[string][]string

func (f fakeRoles) GetRole(_ context.Context, name string) (resources.Role, error) {
	trust, ok := f[name]
	if !ok {
		return resources.Role{}, resources.ErrNotFound
	}
	return resources.Role{Name: name, Trust: trust}, nil
}

// RoleTrust makes fakeRoles a resources.TrustReader, as AWSIAM is: the check must not depend on GetRole.
func (f fakeRoles) RoleTrust(ctx context.Context, name string) ([]string, error) {
	role, err := f.GetRole(ctx, name)
	return role.Trust, err
}

func (f fakeRoles) CreateRole(context.Context, string, []string, string, map[string]string) (resources.Role, error) {
	panic("not used")
}
func (f fakeRoles) UpdateTrust(context.Context, string, []string) error { panic("not used") }
func (f fakeRoles) PutPolicy(context.Context, string, string, map[string]any) error {
	panic("not used")
}

func TestVerifyRoleChange(t *testing.T) {
	lambdaTrust := []string{LambdaTrustPrincipal}
	change := RoleChange{FunctionName: "live-stats-dev-fn", Alias: "live", From: "old-role", To: "arn:aws:iam::123456789012:role/shared-role-dev"}
	tests := []struct {
		name    string
		roles   fakeRoles
		wantErr string
	}{
		{"ok", fakeRoles{"shared-role-dev": lambdaTrust, "old-role": lambdaTrust}, ""},
		{"new role missing", fakeRoles{"old-role": lambdaTrust}, "new execution role arn:aws:iam::123456789012:role/shared-role-dev does not exist"},
		{"new role without lambda trust", fakeRoles{"shared-role-dev": {"ec2.amazonaws.com"}, "old-role": lambdaTrust}, "does not trust lambda.amazonaws.com"},
		{"previous role deleted", fakeRoles{"shared-role-dev": lambdaTrust}, "previous execution role old-role no longer exists"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &Deployer{roles: tt.roles}
			err := d.VerifyRoleChange(context.Background(), change)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestRoleNameFromARN(t *testing.T) {
	if got := resources.RoleName("arn:aws:iam::123456789012:role/platform/shared-role-dev"); got != "shared-role-dev" {
		t.Fatalf("RoleName = %q", got)
	}
	if got := resources.RoleName("plain-role"); got != "plain-role" {
		t.Fatalf("RoleName = %q", got)
	}
}
