package planner

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The planner packages do not open spans: G1 opens recovery.plan and passes it
// the telemetry.PlanInfo these pure functions return, merged with
// MergeTraceInfo:
//
//	ctx, end := telemetry.Start(ctx, telemetry.SpanPlan, planner.MergeTraceInfo(
//		planner.TraceInfo(classified),
//		planner.DriftTraceInfo(drift),
//		planner.IAMTraceInfo(decision, err)))
//
// The drift.detected event belongs to G1 (CONTRACTS, "Events"), so nothing
// here emits events. The info carries counts and function keys only: never
// field values, environment values or IAM statements.

// TraceInfo counts the classified functions for the plan.functions.* attributes.
//
//   - new: CREATE; delete: DELETE; unchanged: NOOP.
//   - changed_code: CODE_ONLY and CODE_AND_CONFIG.
//   - changed_config: CONFIG_ONLY that publishes a new version, and
//     CODE_AND_CONFIG (such a function counts in both changed_code and
//     changed_config, so a query for "functions with code changes" is exact).
//   - runtime_only: CONFIG_ONLY where only out-of-version fields changed
//     (concurrency, tags, async invoke): no new version, no alias move.
//
// DRIFT and UNSUPPORTED_CHANGE are never returned by Classify and are not
// counted. Drift fields of the result are left for DriftTraceInfo.
func TraceInfo(res ClassifyResult) telemetry.PlanInfo {
	var p telemetry.PlanInfo
	for _, f := range res.Functions {
		switch f.Class {
		case model.ClassCreate:
			p.New++
		case model.ClassDelete:
			p.Delete++
		case model.ClassNoop:
			p.Unchanged++
		case model.ClassCodeOnly:
			p.ChangedCode++
		case model.ClassCodeAndConfig:
			p.ChangedCode++
			p.ChangedConfig++
		case model.ClassConfigOnly:
			if f.OutOfVersionOnly {
				p.RuntimeOnly++
			} else {
				p.ChangedConfig++
			}
		}
	}
	return p
}

// DriftTraceInfo reports plan.drift.detected and plan.drift.functions: the
// sorted, de-duplicated keys of the functions with drift. Telemetry bounds the
// list when it writes it. The changed values never leave the report.
func DriftTraceInfo(rep DriftReport) telemetry.PlanInfo {
	set := map[string]struct{}{}
	for _, d := range rep.Drifts {
		set[d.Function] = struct{}{}
	}
	return telemetry.PlanInfo{
		DriftDetected:  rep.Drifted(),
		DriftFunctions: slices.Sorted(maps.Keys(set)),
	}
}

// IAMTraceInfo reports plan.iam.removals: the permissions the deploy removes,
// both when they were authorized (d.Removed) and when CheckIAMRule rejected
// them (*IAMRemovalError), so a blocked plan still shows what it tried.
//
// Limit: *IAMRemovalOnlyError (an --allow-iam-removal deploy that also adds or
// changes things) does not carry the removals, so plan.iam.removals is 0 for it.
// Reporting them needs a contract change in L5 (Removed on that error), which
// is requested, not done here.
func IAMTraceInfo(d IAMDecision, err error) telemetry.PlanInfo {
	n := len(d.Removed)
	var re *IAMRemovalError
	if errors.As(err, &re) {
		n = len(re.Removed)
	}
	return telemetry.PlanInfo{IAMRemovals: int64(n)}
}

// MergeTraceInfo adds the counts of its parts, ORs DriftDetected and unions the
// drift function lists (sorted, without duplicates).
func MergeTraceInfo(parts ...telemetry.PlanInfo) telemetry.PlanInfo {
	var out telemetry.PlanInfo
	drift := map[string]struct{}{}
	for _, p := range parts {
		out.New += p.New
		out.ChangedCode += p.ChangedCode
		out.ChangedConfig += p.ChangedConfig
		out.RuntimeOnly += p.RuntimeOnly
		out.Unchanged += p.Unchanged
		out.Delete += p.Delete
		out.IAMRemovals += p.IAMRemovals
		out.DriftDetected = out.DriftDetected || p.DriftDetected
		for _, f := range p.DriftFunctions {
			drift[f] = struct{}{}
		}
	}
	if len(drift) > 0 {
		out.DriftFunctions = slices.Sorted(maps.Keys(drift))
	}
	return out
}

// FunctionMetas is what the plan says about each function (by name) for its
// deploy.function span: the fields that change, the NAMES of the environment
// variables that change (never their values), and the configuration the new
// version will have. observed is the snapshot the plan was made against.
func FunctionMetas(m model.Manifest, observed model.Snapshot, res ClassifyResult) map[string]telemetry.FunctionMeta {
	out := make(map[string]telemetry.FunctionMeta, len(res.Functions))
	for _, cf := range res.Functions {
		d, wanted := m.Functions[cf.Key]
		o := observed.Functions[cf.Key].Published
		meta := telemetry.FunctionMeta{
			ChangedFields: slices.Sorted(slices.Values(slices.Concat(cf.ConfigFields, cf.OutOfVersionFields))),
			MemoryMB:      int64(o.MemoryMB), TimeoutS: int64(o.TimeoutSec), Runtime: o.Runtime,
		}
		if len(o.Architectures) > 0 {
			meta.Architecture = o.Architectures[0]
		}
		if wanted { // what the deploy asks for wins over what is there now
			if v, ok := desiredNumber(d, ClassifyKeyMemory); ok {
				meta.MemoryMB = v
			}
			if v, ok := desiredNumber(d, ClassifyKeyTimeout); ok {
				meta.TimeoutS = v
			}
			if v, ok := desiredString(d, ClassifyKeyRuntime); ok {
				meta.Runtime = v
			}
			if a := desiredArchitecture(d); a != "" {
				meta.Architecture = a
			}
			if slices.Contains(cf.ConfigFields, ClassifyKeyEnv) {
				meta.ChangedEnvKeys = changedEnvKeys(d, o)
			}
			meta.Trigger = triggerOf(d)
		}
		meta.ChangedFields = slices.Compact(meta.ChangedFields)
		out[cf.Name] = meta
	}
	return out
}

func desiredNumber(d model.ManifestFunction, key string) (int64, bool) {
	v, ok, err := classifyValue(d.Config, key)
	if err != nil || !ok {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	}
	return 0, false
}

func desiredString(d model.ManifestFunction, key string) (string, bool) {
	v, ok, err := classifyValue(d.Config, key)
	if err != nil || !ok {
		return "", false
	}
	s, isStr := v.(string)
	return s, isStr && s != ""
}

// desiredArchitecture is the architecture the deploy asks for, normalized like
// the deployer does (x86_64 stays, anything else is arm64); empty when the
// manifest says nothing about it.
func desiredArchitecture(d model.ManifestFunction) string {
	if v, ok, err := classifyValue(d.Config, ClassifyKeyArchitectures); err == nil && ok {
		if list, isList := v.([]any); isList && len(list) > 0 {
			if s, isStr := list[0].(string); isStr {
				return normalizeArch(s)
			}
		}
	}
	if s, ok := desiredString(d, ClassifyKeyArchitecture); ok {
		return normalizeArch(s)
	}
	return ""
}

func normalizeArch(a string) string {
	if a == "x86_64" {
		return a
	}
	return "arm64"
}

// changedEnvKeys lists the NAMES of the variables that are added, removed or
// have another value. Values are compared and dropped here: they never leave.
func changedEnvKeys(d model.ManifestFunction, o model.PublishedConfig) []string {
	v, ok, err := classifyValue(d.Config, ClassifyKeyEnv)
	if err != nil || !ok {
		return nil
	}
	want, err := classifyStringMap(v)
	if err != nil {
		return nil
	}
	var names []string
	for k, val := range want {
		if cur, has := o.Env[k]; !has || cur != val {
			names = append(names, k)
		}
	}
	for k := range o.Env {
		if _, has := want[k]; !has {
			names = append(names, k)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// triggerOf names the events of the function: http (an HTTP API route), or the
// event type (sqs, schedule, eventBridge, ...); several are joined with ",".
func triggerOf(d model.ManifestFunction) string {
	v, ok, err := classifyValue(d.Config, "events")
	if err != nil || !ok {
		return ""
	}
	list, _ := v.([]any)
	seen := map[string]bool{}
	for _, e := range list {
		ev, isMap := e.(map[string]any)
		if !isMap {
			continue
		}
		for k := range ev {
			if k == "httpApi" || k == "http" {
				k = "http"
			}
			seen[k] = true
		}
	}
	return strings.Join(slices.Sorted(maps.Keys(seen)), ",")
}
