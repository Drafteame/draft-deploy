package plan

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type LambdaState struct {
	Exists       bool
	Runtime      string
	Architecture string
	MemorySize   int
	Timeout      int
	Role         string
	Environment  map[string]string
	Layers       []string
	VPC          *config.VPCConfig
	Reserved     *int
	Provisioned  *int
	Tags         map[string]string
	Alias        string
	LiveVersion  string
	SplitAlias   bool
	Latest       *LambdaVersionState
	Live         *LambdaVersionState
	Destinations *config.Destinations
}

// CompareLambda compares configuration only. Code hashes and version IDs are
// intentionally absent: plan describes deployable configuration, not code.
func CompareLambda(desired config.ResolvedFunction, tags map[string]string, observed LambdaState) (Change, []Warning) {
	id := ResourceIdentity{Type: "Lambda", Name: desired.AWSName}
	if !observed.Exists {
		return Change{Resource: id, Action: Create, Diffs: []Difference{
			{Field: "memorySize", Desired: desired.MemorySize},
			{Field: "timeout", Desired: desired.Timeout},
			{Field: "runtime", Desired: desired.Runtime},
			{Field: "architecture", Desired: desired.Architecture},
			{Field: "role", Desired: desired.Role},
		}}, nil
	}

	change := Change{Resource: id, Action: Update}
	add := func(field string, observedValue, desiredValue any) {
		if !reflect.DeepEqual(observedValue, desiredValue) {
			change.Diffs = append(change.Diffs, Difference{Field: field, Observed: observedValue, Desired: desiredValue})
		}
	}
	add("memorySize", observed.MemorySize, desired.MemorySize)
	add("timeout", observed.Timeout, desired.Timeout)
	add("runtime", observed.Runtime, desired.Runtime)
	add("architecture", observed.Architecture, desired.Architecture)
	add("role", observed.Role, desired.Role)
	if !reflect.DeepEqual(observed.Environment, desired.Environment) {
		change.Diffs = append(change.Diffs, Difference{Field: "environment", Observed: redactedEnvironment(observed.Environment, desired.Environment), Desired: redactedEnvironment(desired.Environment, observed.Environment)})
	}
	add("layers", sorted(observed.Layers), sorted(desired.Layers))
	add("vpc", normalizeVPC(observed.VPC), normalizeVPC(desired.VPC))
	add("reservedConcurrency", valueOrNil(observed.Reserved), valueOrNil(desired.Concurrency))
	add("provisionedConcurrency", valueOrNil(observed.Provisioned), valueOrNil(desired.ProvisionedConcurrency))
	add("tags", managedTags(observed.Tags), managedTags(tags))
	add("destinations", observed.Destinations, desired.Destinations)
	if observed.SplitAlias {
		return change, []Warning{{Resource: &id, Code: "split-alias", Message: fmt.Sprintf("alias %q routes traffic to multiple versions", desired.Alias)}}
	}
	return change, nil
}

// CompareLambdaLatest reports drift in the mutable $LATEST configuration
// separately from the alias that currently serves traffic.
func CompareLambdaLatest(desired config.ResolvedFunction, observed LambdaState) (Change, bool) {
	if !observed.Exists || observed.Latest == nil || observed.Live == nil {
		return Change{}, false
	}
	live := observed.Live
	latest := observed.Latest
	change := Change{Resource: ResourceIdentity{Type: "Lambda $LATEST", Name: desired.AWSName}, Action: Update}
	add := func(field string, old, current any) {
		if !reflect.DeepEqual(old, current) {
			change.Diffs = append(change.Diffs, Difference{Field: field, Observed: old, Desired: current})
		}
	}
	add("memorySize", latest.MemorySize, live.MemorySize)
	add("timeout", latest.Timeout, live.Timeout)
	add("runtime", latest.Runtime, live.Runtime)
	add("architecture", latest.Architecture, live.Architecture)
	add("role", latest.Role, live.Role)
	if !reflect.DeepEqual(latest.Environment, live.Environment) {
		change.Diffs = append(change.Diffs, Difference{Field: "environment", Observed: redactedEnvironment(latest.Environment, live.Environment), Desired: redactedEnvironment(live.Environment, latest.Environment)})
	}
	add("layers", sorted(latest.Layers), sorted(live.Layers))
	add("vpc", normalizeVPC(latest.VPC), normalizeVPC(live.VPC))
	return change, len(change.Diffs) > 0
}

func redactedEnvironment(values, other map[string]string) map[string]string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	for key := range other {
		found := false
		for _, existing := range keys {
			if existing == key {
				found = true
				break
			}
		}
		if !found {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	result := make(map[string]string, len(keys))
	for _, key := range keys {
		result[key] = "<redacted>"
	}
	return result
}

func managedTags(values map[string]string) map[string]string {
	result := map[string]string{}
	for key, value := range values {
		if !strings.HasPrefix(strings.ToLower(key), "aws:") {
			result[key] = value
		}
	}
	return result
}

func normalizeVPC(vpc *config.VPCConfig) any {
	if vpc == nil {
		return nil
	}
	return map[string][]string{"securityGroupIds": sorted(vpc.SecurityGroupIDs), "subnetIds": sorted(vpc.SubnetIDs)}
}

func sorted(values []string) []string {
	result := append([]string(nil), values...)
	sort.Strings(result)
	return result
}

func valueOrNil(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}
