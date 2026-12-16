package resources

import (
	"context"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type fakeIAM struct {
	role                                         Role
	creates, trust, policies, attaches, detaches int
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

func (f *fakeIAM) AttachManagedPolicy(_ context.Context, _, arn string) error {
	f.attaches++
	f.role.ManagedPolicies = append(f.role.ManagedPolicies, arn)
	return nil
}
func (f *fakeIAM) DetachManagedPolicy(_ context.Context, _, arn string) error {
	f.detaches++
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

func TestPhysicalRoleName(t *testing.T) {
	spec := config.ResourceSpec{Name: "execution", ManagedBy: config.ManagedBy}
	if got := spec.PhysicalRoleName("orders", "dev"); got != "orders-dev-execution" {
		t.Fatalf("empty roleName: %q", got)
	}
	spec.RoleName = "LiveStatsLambdaRole-dev"
	if got := spec.PhysicalRoleName("orders", "dev"); got != "LiveStatsLambdaRole-dev" {
		t.Fatalf("roleName: %q", got)
	}
}

func TestEnsureRoleAdoptsATaggedRoleAndOnlyAttachesMissingManagedPolicies(t *testing.T) {
	spec := config.ResourceSpec{Name: "execution", ManagedBy: config.ManagedBy, RoleName: "Live-dev", ManagedPolicyArns: []string{"arn:aws:iam::aws:policy/A", "arn:aws:iam::aws:policy/B"}}
	f := &fakeIAM{role: Role{Name: "Live-dev", ManagedBy: config.ManagedBy, Trust: []string{"lambda.amazonaws.com"}, ManagedPolicies: []string{"arn:aws:iam::aws:policy/A", "arn:aws:iam::aws:policy/C"}}}
	res, err := EnsureRole(context.Background(), f, "orders", "dev", spec, []string{"lambda.amazonaws.com"}, nil)
	if err != nil || f.creates != 0 || f.attaches != 1 || f.detaches != 0 || !res.Updated {
		t.Fatalf("creates=%d attaches=%d detaches=%d res=%+v err=%v", f.creates, f.attaches, f.detaches, res, err)
	}
	if _, err := EnsureRoleDetaching(context.Background(), f, "orders", "dev", spec, []string{"lambda.amazonaws.com"}, nil, true); err != nil || f.detaches != 1 {
		t.Fatalf("detaches=%d err=%v", f.detaches, err)
	}
}

func TestEnsureRoleCreatesWithManagedPolicies(t *testing.T) {
	f := &fakeIAM{}
	spec := config.ResourceSpec{Name: "execution", ManagedBy: config.ManagedBy, RoleName: "Live-dev", ManagedPolicyArns: []string{"arn:aws:iam::aws:policy/A"}}
	if _, err := EnsureRole(context.Background(), f, "orders", "dev", spec, []string{"lambda.amazonaws.com"}, nil); err != nil || f.creates != 1 || f.attaches != 1 || f.role.Name != "Live-dev" {
		t.Fatalf("creates=%d attaches=%d name=%q err=%v", f.creates, f.attaches, f.role.Name, err)
	}
}
