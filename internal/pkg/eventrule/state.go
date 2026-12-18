package eventrule

import ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"

// The "enabled" of an event is the state of its trigger. When it is set, every
// deploy applies it to the rule or the event source mapping, new or existing.
// When it is not set, a new trigger is created enabled and an existing one keeps
// the state it has in AWS.

// EnabledOnCreate is the state a new trigger is created with.
func EnabledOnCreate(enabled *bool) bool {
	return enabled == nil || *enabled
}

// RuleState is the EventBridge state of an explicit enabled.
func RuleState(enabled bool) ebtypes.RuleState {
	if enabled {
		return ebtypes.RuleStateEnabled
	}

	return ebtypes.RuleStateDisabled
}
