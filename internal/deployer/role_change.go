package deployer

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

// LambdaTrustPrincipal is the service principal a function role must trust.
const LambdaTrustPrincipal = "lambda.amazonaws.com"

// RoleChange is a change of the execution role of a function whose live alias does not split traffic. The
// previous role is the role of the live version: a rollback to that version runs with it.
type RoleChange struct {
	FunctionName string
	Alias        string
	From         string
	To           string
}

// String is the line that plan and deploy print for the change.
func (c RoleChange) String() string {
	return fmt.Sprintf("execution role: %s -> %s", c.From, c.To)
}

// RoleChangeOf reports whether desired changes the execution role of a live alias. A split alias is never a
// change here (CheckRoleCompatibility refuses it), and a live alias without a known role is not one either.
func RoleChangeOf(desired config.ResolvedFunction, observed RoleObservation) (RoleChange, bool) {
	if !observed.Exists || !observed.AliasExists || observed.SplitAlias || observed.CurrentRole == "" {
		return RoleChange{}, false
	}
	if observed.CurrentRole == desired.Role {
		return RoleChange{}, false
	}
	return RoleChange{FunctionName: desired.AWSName, Alias: desired.Alias, From: observed.CurrentRole, To: desired.Role}, true
}

// RoleName returns the name of a role given as a name or as an ARN.
func RoleName(role string) string {
	if i := strings.LastIndex(role, "/"); i >= 0 {
		return role[i+1:]
	}
	return role
}

// WithRoles returns d with the IAM reader that VerifyRoleChange and the external role check use.
func (d *Deployer) WithRoles(r resources.IAM) *Deployer {
	d.roles = r
	return d
}

// VerifyRoleChange checks a role change against IAM before anything is written. The new role must exist and
// trust lambda.amazonaws.com, and the previous role must still exist: a rollback to the live version and the
// old version during a gradual rollout both run with it. Nothing is written.
func (d *Deployer) VerifyRoleChange(ctx context.Context, c RoleChange) error {
	to, err := d.roles.GetRole(ctx, RoleName(c.To))
	if errors.Is(err, resources.ErrNotFound) {
		return fmt.Errorf("%s: new execution role %s does not exist; create it before changing the alias %s", c.FunctionName, c.To, c.Alias)
	}
	if err != nil {
		return fmt.Errorf("%s: reading new execution role %s: %w", c.FunctionName, c.To, err)
	}
	if !contains(to.Trust, LambdaTrustPrincipal) {
		return fmt.Errorf("%s: new execution role %s does not trust %s", c.FunctionName, c.To, LambdaTrustPrincipal)
	}
	_, err = d.roles.GetRole(ctx, RoleName(c.From))
	if errors.Is(err, resources.ErrNotFound) {
		return fmt.Errorf("%s: previous execution role %s no longer exists; a rollback to version of alias %s would fail", c.FunctionName, c.From, c.Alias)
	}
	if err != nil {
		return fmt.Errorf("%s: reading previous execution role %s: %w", c.FunctionName, c.From, err)
	}
	return nil
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
