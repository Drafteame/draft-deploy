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
	// AliasMissing: the function exists but the alias the PKL names does not (a function adopted from Serverless
	// before its first deploy). The deploy creates the alias; nothing is live yet.
	AliasMissing bool
}

// CompareLambda compares configuration only. Code hashes and version IDs are
// intentionally absent: plan describes deployable configuration, not code.
func CompareLambda(desired config.ResolvedFunction, tags map[string]string, observed LambdaState) (Change, []Warning) {
	id := ResourceIdentity{Type: "Lambda", Name: desired.AWSName}
	if observed.Exists && observed.AliasMissing && observed.Latest != nil {
		// No live version yet: the first deploy publishes $LATEST, so its configuration is what the function will have.
		// The alias itself is reported by AliasCreateOf.
		observed = withVersion(observed, observed.Latest)
	}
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
	add("execution role", observed.Role, desired.Role)
	if obsEnv, wantEnv := withoutReleaseMetadata(observed.Environment, desired.Environment); !reflect.DeepEqual(obsEnv, wantEnv) {
		change.Diffs = append(change.Diffs, Difference{Field: "environment", Observed: redactedEnvironment(obsEnv, wantEnv, true), Desired: redactedEnvironment(obsEnv, wantEnv, false)})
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

// AliasCreateOf is the change of an alias the deploy creates (the function has no live alias yet).
func AliasCreateOf(desired config.ResolvedFunction) Change {
	return Change{Resource: ResourceIdentity{Type: "Lambda alias", Name: desired.AWSName + ":" + desired.Alias}, Action: Create}
}

// withVersion returns the observed state with the configuration of v in its top-level fields (what compares against desired).
func withVersion(s LambdaState, v *LambdaVersionState) LambdaState {
	s.Runtime, s.Architecture, s.MemorySize, s.Timeout, s.Role = v.Runtime, v.Architecture, v.MemorySize, v.Timeout, v.Role
	s.Environment, s.Layers, s.VPC = v.Environment, v.Layers, v.VPC
	return s
}

// CompareLambdaLatest reports drift in the mutable $LATEST configuration
// separately from the alias that currently serves traffic.
func CompareLambdaLatest(desired config.ResolvedFunction, observed LambdaState) (Change, bool) {
	if !observed.Exists || observed.Latest == nil || observed.Live == nil {
		return Change{}, false
	}
	latest := observed.Latest
	change := Change{Resource: ResourceIdentity{Type: "Lambda $LATEST", Name: desired.AWSName}, Action: Update}
	add := func(field string, old, current any) {
		if !reflect.DeepEqual(old, current) {
			change.Diffs = append(change.Diffs, Difference{Field: field, Observed: old, Desired: current})
		}
	}
	add("memorySize", latest.MemorySize, desired.MemorySize)
	add("timeout", latest.Timeout, desired.Timeout)
	add("runtime", latest.Runtime, desired.Runtime)
	add("architecture", latest.Architecture, desired.Architecture)
	add("execution role", latest.Role, desired.Role)
	if obsEnv, wantEnv := withoutReleaseMetadata(latest.Environment, desired.Environment); !reflect.DeepEqual(obsEnv, wantEnv) {
		change.Diffs = append(change.Diffs, Difference{Field: "environment", Observed: redactedEnvironment(obsEnv, wantEnv, true), Desired: redactedEnvironment(obsEnv, wantEnv, false)})
	}
	add("layers", sorted(latest.Layers), sorted(desired.Layers))
	add("vpc", normalizeVPC(latest.VPC), normalizeVPC(desired.VPC))
	return change, len(change.Diffs) > 0
}

// withoutReleaseMetadata returns both environments without the release metadata variables that exist on both sides. The
// deploy keeps the deployed values of those variables for a function whose code did not change, and plan cannot see the
// code, so a difference in them only says that another commit was deployed. A variable the function does not have, or
// the PKL does not declare, still differs. The maps passed in are not modified.
func withoutReleaseMetadata(observed, desired map[string]string) (map[string]string, map[string]string) {
	var drop []string
	for _, name := range config.ReleaseMetadataVars {
		_, inObserved := observed[name]
		_, inDesired := desired[name]
		if inObserved && inDesired {
			drop = append(drop, name)
		}
	}
	if len(drop) == 0 {
		return observed, desired
	}
	strip := func(m map[string]string) map[string]string {
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[k] = v
		}
		for _, name := range drop {
			delete(out, name)
		}
		return out
	}
	return strip(observed), strip(desired)
}

func redactedEnvironment(observed, desired map[string]string, observedSide bool) map[string]string {
	keys := make([]string, 0, len(observed)+len(desired))
	for key := range observed {
		keys = append(keys, key)
	}
	for key := range desired {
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
		_, inObserved := observed[key]
		_, inDesired := desired[key]
		switch {
		case inObserved && inDesired:
			if observed[key] == desired[key] {
				continue
			}
			result[key] = "<modified>"
		case observedSide && inObserved:
			result[key] = "<removed>"
		case !observedSide && inDesired:
			result[key] = "<added>"
		default:
			result[key] = "<absent>"
		}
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
	if vpc == nil || (len(vpc.SecurityGroupIDs) == 0 && len(vpc.SubnetIDs) == 0) {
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
