package opsapi

import "slices"

// Action is what a request wants to do. The POC only knows ActionRead; the
// actions of the design (dispatch of a deploy, rollback, revert, resume,
// cancel, takeover) are not implemented and are denied by construction.
type Action string

// ActionRead reads the recorded state of a service.
const ActionRead Action = "read"

// Decision is the result of an authorization check. Reason is recorded in the
// audit and never sent to the caller.
type Decision struct {
	Allow  bool
	Reason string
}

// Policy decides who may do what.
//
// Reads are open to every holder of ReadPermission, for every service and stage:
// the recorded state carries no secrets and an incident must not wait on team
// membership. Per-team ownership (entity.datadog.yaml metadata.owner) and the
// prod approval rule apply to actions, which this POC does not implement.
type Policy struct {
	// ReadPermission is the WorkOS permission that allows reads (deploys.read).
	ReadPermission string
	// AllowSimulated must be true for a simulated Principal to be authorized.
	AllowSimulated bool
}

// Authorize decides one request.
func (p Policy) Authorize(who Principal, action Action) Decision {
	if who.Simulated && !p.AllowSimulated {
		return Decision{Reason: "simulated identity refused"}
	}
	if action != ActionRead {
		return Decision{Reason: "action not implemented: " + string(action)}
	}
	if p.ReadPermission != "" && slices.Contains(who.Permissions, p.ReadPermission) {
		return Decision{Allow: true, Reason: "holds " + p.ReadPermission}
	}
	return Decision{Reason: "missing permission " + p.ReadPermission}
}
