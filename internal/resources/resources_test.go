package resources

import (
	"context"
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type fakeIAM struct {
	role                     Role
	creates, trust, policies int
}

func (f *fakeIAM) GetRole(context.Context, string) (Role, error) {
	if f.role.Name == "" {
		return Role{}, errors.New("not found")
	}
	return f.role, nil
}
func (f *fakeIAM) CreateRole(_ context.Context, name string, trust []string, owner string, _ map[string]string) (Role, error) {
	f.creates++
	f.role = Role{Name: name, ManagedBy: owner, Trust: trust}
	return f.role, nil
}
func (f *fakeIAM) UpdateTrust(context.Context, string, []string) error { f.trust++; return nil }
func (f *fakeIAM) PutPolicy(context.Context, string, string, map[string]any) error {
	f.policies++
	return nil
}

func TestEnsureRoleCreatesAndUpdatesOnlyOwned(t *testing.T) {
	f := &fakeIAM{}
	_, err := EnsureRole(context.Background(), f, "orders", "dev", config.ResourceSpec{Name: "execution", ManagedBy: config.ManagedBy}, []string{"lambda.amazonaws.com"}, map[string]config.PolicyConfig{"runtime": {Document: map[string]any{"Statement": []any{}}}})
	if err != nil || f.creates != 1 || f.policies != 1 {
		t.Fatalf("create=%d policies=%d err=%v", f.creates, f.policies, err)
	}
	f.role.ManagedBy = "terraform"
	if _, err := EnsureRole(context.Background(), f, "orders", "dev", config.ResourceSpec{Name: "execution", ManagedBy: config.ManagedBy}, nil, nil); err == nil {
		t.Fatal("expected ownership conflict")
	}
}
