package planner

import (
	"errors"
	"maps"
	"slices"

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

// The planner errors that describe a bad input or a rejected rule teach
// telemetry their error.class (G1 puts them on recovery.plan).
func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrClassifyInput), errors.Is(err, ErrIAMRemoval),
			errors.Is(err, ErrIAMReasonRequired), errors.Is(err, ErrIAMRemovalOnly):
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}
