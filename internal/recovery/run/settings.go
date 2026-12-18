package run

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
)

// Defaults Lambda applies when a field is absent (the same assumption X3 makes).
const (
	defaultEphemeralMB = 512
	defaultTracing     = "PassThrough"
	defaultSnapStart   = "None"
)

// cfgValue returns the desired value of a manifest field after a JSON round
// trip (numbers float64, lists []any, objects map[string]any). present is false
// for an absent or PRESERVE field; REMOVE is present with a nil value.
func cfgValue(m model.ManifestFunction, key string) (v any, present bool, err error) {
	f, ok := m.Config[key]
	if !ok || f.Action == model.FieldPreserve {
		return nil, false, nil
	}
	if f.Action == model.FieldRemove || f.Value == nil {
		return nil, true, nil
	}
	raw, err := json.Marshal(f.Value)
	if err != nil {
		return nil, false, fmt.Errorf("%w: field %q: %v", planner.ErrClassifyInput, key, err)
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false, fmt.Errorf("%w: field %q: %v", planner.ErrClassifyInput, key, err)
	}
	return v, true, nil
}

func cfgString(m model.ManifestFunction, key string) string {
	v, _, _ := cfgValue(m, key)
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	}
	return ""
}

func cfgInt(m model.ManifestFunction, key string) int32 {
	v, _, _ := cfgValue(m, key)
	if f, ok := v.(float64); ok {
		return int32(f)
	}
	return 0
}

func cfgStrings(m model.ManifestFunction, key string) []string {
	v, _, _ := cfgValue(m, key)
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func cfgMap(m model.ManifestFunction, key string) map[string]string {
	v, _, _ := cfgValue(m, key)
	obj, _ := v.(map[string]any)
	out := make(map[string]string, len(obj))
	for k, e := range obj {
		out[k] = fmt.Sprint(e)
	}
	return out
}

// cfgInt32Ptr is the desired concurrency: nil for REMOVE, ok=false when not compared.
func cfgInt32Ptr(m model.ManifestFunction, key string) (p *int32, ok bool) {
	v, present, _ := cfgValue(m, key)
	if !present {
		return nil, false
	}
	if f, isNum := v.(float64); isNum {
		n := int32(f)
		return &n, true
	}
	return nil, true
}

func arch(m model.ManifestFunction) string {
	if a := cfgStrings(m, planner.ClassifyKeyArchitectures); len(a) > 0 && a[0] == "x86_64" {
		return "x86_64"
	}
	if cfgString(m, planner.ClassifyKeyArchitecture) == "x86_64" && len(cfgStrings(m, planner.ClassifyKeyArchitectures)) == 0 {
		return "x86_64"
	}
	return "arm64"
}

// changeSettings builds the Settings of an UPDATE_PUBLISHED_CONFIG step: only
// the fields that Classify found different are set (zero is PRESERVE for X3).
func changeSettings(m model.ManifestFunction, fields []string) lambdasteps.Settings {
	var s lambdasteps.Settings
	var vpc bool
	for _, f := range fields {
		switch f {
		case planner.ClassifyKeyRuntime:
			s.Runtime = cfgString(m, f)
		case planner.ClassifyKeyHandler:
			s.Handler = cfgString(m, f)
		case planner.ClassifyKeyMemory:
			s.MemoryMB = cfgInt(m, f)
		case planner.ClassifyKeyTimeout:
			s.TimeoutSec = cfgInt(m, f)
		case planner.ClassifyKeyLayers:
			s.Layers = cfgStrings(m, f)
		case planner.ClassifyKeyEnv:
			s.Env = cfgMap(m, f)
		case planner.ClassifyKeySnapStart:
			s.SnapStart = cfgString(m, f)
		case planner.ClassifyKeyTracing:
			s.Tracing = cfgString(m, f)
		case planner.ClassifyKeyRole:
			s.Role = cfgString(m, f)
		case planner.ClassifyKeyVPCSubnets, planner.ClassifyKeyVPCSecurityGroups:
			vpc = true
		}
	}
	if vpc {
		s.VPC = &lambdasteps.VPC{
			SubnetIDs:        slices.Clone(cfgStrings(m, planner.ClassifyKeyVPCSubnets)),
			SecurityGroupIDs: slices.Clone(cfgStrings(m, planner.ClassifyKeyVPCSecurityGroups)),
		}
	}
	return s
}

// BaselineSettings builds the COMPLETE configuration X3 Publish needs as its
// Baseline, from the in-memory observation of $LATEST (the values come from the
// snapshot of THIS run, never from the persisted baseline, which holds env keys
// only). It fails with *IncompleteSnapshotError when the snapshot lacks fields X3
// requires.
//
// TODO(L1 round): L1 does not read yet FunctionSnapshot.Latest,
// VersionCodeSHA256 nor PublishedConfig.EphemeralStorageMB, DeadLetter,
// KMSKeyArn, FileSystemConfigs, Logging and VPCIPv6AllowedForDualStack. Until it
// does, an existing function that needs a PUBLISH_VERSION cannot get its plan.
// Nothing is guessed: guessing would make X3 compare against invented values.
func BaselineSettings(key string, fs model.FunctionSnapshot) (lambdasteps.Settings, error) {
	c := fs.Latest
	var missing []string
	if c.Runtime == "" || c.Handler == "" || c.Role == "" || c.MemoryMB == 0 || c.TimeoutSec == 0 || len(c.Architectures) == 0 {
		missing = append(missing, "latest (configuration of $LATEST)")
	}
	if c.EphemeralStorageMB == 0 {
		missing = append(missing, "ephemeralStorageMb")
	}
	if c.Tracing == "" {
		missing = append(missing, "tracing")
	}
	if fs.RevisionID == "" {
		missing = append(missing, "revisionId")
	}
	if len(missing) > 0 {
		return lambdasteps.Settings{}, &IncompleteSnapshotError{Function: key, Missing: missing}
	}
	s := lambdasteps.Settings{
		Runtime: c.Runtime, Handler: c.Handler, Role: c.Role, Architecture: c.Architectures[0],
		MemoryMB: c.MemoryMB, TimeoutSec: c.TimeoutSec, EphemeralMB: c.EphemeralStorageMB,
		SnapStart: orDefault(c.SnapStart, defaultSnapStart), Tracing: c.Tracing,
		Layers: slices.Clone(c.Layers), Env: maps.Clone(c.Env),
	}
	if c.KMSKeyArn != "" {
		s.KMSKeyARN = &c.KMSKeyArn
	}
	if c.DeadLetter != "" {
		s.DeadLetterARN = &c.DeadLetter
	}
	if len(c.VPCSubnetIDs) > 0 || len(c.VPCSecurityGroupIDs) > 0 {
		s.VPC = &lambdasteps.VPC{SubnetIDs: slices.Clone(c.VPCSubnetIDs), SecurityGroupIDs: slices.Clone(c.VPCSecurityGroupIDs), IPv6DualStack: c.VPCIPv6AllowedForDualStack}
	}
	for _, f := range c.FileSystemConfigs {
		s.FileSystems = append(s.FileSystems, lambdasteps.FileSystem{ARN: f.ARN, MountPath: f.LocalMountPath})
	}
	if c.Logging != nil {
		s.Logging = &lambdasteps.Logging{Format: c.Logging.LogFormat, ApplicationLevel: c.Logging.ApplicationLogLevel, SystemLevel: c.Logging.SystemLogLevel, LogGroup: c.Logging.LogGroup}
	}
	return s, nil
}

// createdBaseline is the full configuration a function has right after
// CREATE_FUNCTION: what the create asked plus Lambda's defaults.
func createdBaseline(m model.ManifestFunction) lambdasteps.Settings {
	s := lambdasteps.Settings{
		Runtime: cfgString(m, planner.ClassifyKeyRuntime), Handler: handlerOf(m), Role: cfgString(m, planner.ClassifyKeyRole),
		Architecture: arch(m), MemoryMB: cfgInt(m, planner.ClassifyKeyMemory), TimeoutSec: cfgInt(m, planner.ClassifyKeyTimeout),
		EphemeralMB: defaultEphemeralMB, SnapStart: defaultSnapStart, Tracing: orDefault(cfgString(m, planner.ClassifyKeyTracing), defaultTracing),
		Layers: cfgStrings(m, planner.ClassifyKeyLayers), Env: cfgMap(m, planner.ClassifyKeyEnv),
	}
	if sn, sg := cfgStrings(m, planner.ClassifyKeyVPCSubnets), cfgStrings(m, planner.ClassifyKeyVPCSecurityGroups); len(sn)+len(sg) > 0 {
		s.VPC = &lambdasteps.VPC{SubnetIDs: sn, SecurityGroupIDs: sg}
	}
	return s
}

func handlerOf(m model.ManifestFunction) string {
	if h := cfgString(m, planner.ClassifyKeyHandler); h != "" {
		return h
	}
	return "bootstrap" // custom runtime packages (provided.al2023), as the deployer sends
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
