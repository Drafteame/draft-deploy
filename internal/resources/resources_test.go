package resources

import (
	"context"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type fakeIAM struct {
	role                     Role
	creates, trust, policies int
}

func (f *fakeIAM) GetRole(context.Context, string) (Role, error) {
	if f.role.Name == "" {
		return Role{}, ErrNotFound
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

func TestEnsureRoleTreatsTrustAsUnorderedSet(t *testing.T) {
	f := &fakeIAM{role: Role{Name: "orders-dev-execution", ManagedBy: config.ManagedBy, Trust: []string{"events.amazonaws.com", "lambda.amazonaws.com"}, Policies: map[string]map[string]any{}}}
	trust := []string{"lambda.amazonaws.com", "events.amazonaws.com"}
	_, err := EnsureRole(context.Background(), f, "orders", "dev", config.ResourceSpec{Name: "execution", ManagedBy: config.ManagedBy}, trust, nil)
	if err != nil || f.trust != 0 {
		t.Fatalf("trust updates=%d err=%v", f.trust, err)
	}
	if trust[0] != "lambda.amazonaws.com" || trust[1] != "events.amazonaws.com" {
		t.Fatalf("trust input mutated: %v", trust)
	}
}

func TestExternalRoleIsCheckedNotWritten(t *testing.T) {
	spec := config.ResourceSpec{Ref: "arn:aws:iam::123456789012:role/SharedLambdaRole-dev"}
	cases := []struct {
		name    string
		role    Role
		wantErr string
	}{
		{"exists and trusts lambda", Role{Name: "SharedLambdaRole-dev", Trust: []string{"lambda.amazonaws.com"}}, ""},
		{"does not exist", Role{}, "does not exist"},
		{"no lambda trust", Role{Name: "SharedLambdaRole-dev", Trust: []string{"ec2.amazonaws.com"}}, "does not trust lambda.amazonaws.com"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeIAM{role: c.role}
			res, err := EnsureRole(context.Background(), f, "live-stats", "dev", spec, nil, nil)
			if c.wantErr == "" {
				if err != nil || res.Role.ARN != spec.Ref {
					t.Fatalf("res = %+v, err = %v", res, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
			if f.creates != 0 || f.trust != 0 || f.policies != 0 {
				t.Fatalf("external role was written: creates=%d trust=%d policies=%d", f.creates, f.trust, f.policies)
			}
		})
	}
}
