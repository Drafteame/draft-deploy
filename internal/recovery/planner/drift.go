package planner

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Drift detection (L3; SPEC #falla, #caos CH-09.2, PLAN §6 L3).
//
// DetectDrift compares what AWS holds NOW (observe, L1) with the baseline of
// the last known good state (S4). Both are OBSERVED photos, so no ssm:
// references have to be resolved (CONTRACTS "Comparing desired with observed").
// The functions are pure: no AWS, no environment, deterministic output. A
// caller must run them BEFORE any write to AWS (CONTRACTS rule 5).
//
// Fields that count as drift (published configuration of the version the
// alias points to, plus what lives outside the version):
//
//	exists                      the function exists in AWS
//	alias, alias.routing        the live alias exists and where it points
//	code.publishedSha256        code of the version the alias points to
//	runtime, handler, memoryMb, timeoutSec, role, snapStart
//	layers                      compared IN ORDER (order matters in Lambda)
//	architectures               compared sorted
//	vpc.subnetIds, vpc.securityGroupIds   compared sorted
//	env.<NAME>                  per variable; values are NEVER reported
//	reservedConcurrency, provisionedConcurrency
//	asyncInvoke.<key>           per key
//	tags.<key>                  per key (a map, order irrelevant)
//
// Ignored on purpose (they change by themselves or by legitimate
// draft-deploy operations, so they are not a console change):
//
//	RevisionId, AliasRevID      change on any operation; they detect races, not drift
//	State, LastUpdateStatus     transient; used only to decide stability
//	ProvisionedStatus/Reason    transient state of provisioned concurrency
//	Versions                    new versions appear on every publish; a change
//	                            that matters shows in alias.routing and
//	                            code.publishedSha256
//	CodeSHA256 ($LATEST)        draft-deploy updates $LATEST before publishing
//
// SnapStart "" and "None" are the same. A function that is in the baseline as
// existing and absent now is drift (deleted by hand). A function that exists
// now and was absent (or missing) in the baseline was created outside the
// flow: it is NOT drift of the baseline, it is reported in
// DriftReport.Unbaselined for the caller (L2 will plan its creation and the
// create will fail by itself if it already exists). A function absent in both
// is not drift.

// Errors for the drift guard; use errors.Is.
var (
	// ErrDrift means AWS differs from the baseline. Use errors.As with *DriftError.
	ErrDrift = errors.New("drift against the baseline")
	// ErrNoBaseline means there is no baseline to compare with (first deploy).
	ErrNoBaseline = errors.New("no baseline to compare with")
	// ErrUnstableObservation means a function was mid-update when observed, so
	// neither drift nor its absence can be asserted. Wait and observe again.
	ErrUnstableObservation = errors.New("observation not stable")
)

// DriftStatus is the outcome of a comparison. The zero value is not valid.
type DriftStatus string

// Drift statuses.
const (
	DriftStatusClean      DriftStatus = "CLEAN"       // compared, nothing changed
	DriftStatusDrift      DriftStatus = "DRIFT"       // someone changed something
	DriftStatusNoBaseline DriftStatus = "NO_BASELINE" // nothing to compare with
	DriftStatusUnstable   DriftStatus = "UNSTABLE"    // observation mid-update
)

const (
	driftHidden = "(value not shown)"
	driftUnset  = "(unset)"
	driftAbsent = "(absent)"
)

// Drift is one changed field of one function.
type Drift struct {
	Function string // function key
	Field    string // see the list above
	Baseline string // value in the baseline
	Observed string // value now
	// Sensitive is true for env variables: Baseline and Observed never carry the
	// value, only (set) or (unset).
	Sensitive bool
}

// DriftReport is the result of DetectDrift.
type DriftReport struct {
	Status DriftStatus
	// Drifts is sorted by function key, then field.
	Drifts []Drift
	// Unstable lists the function keys observed mid-update, sorted.
	Unstable []string
	// Unbaselined lists functions that exist now and not in the baseline
	// (created outside the flow). Informational, not drift. Sorted.
	Unbaselined []string
	// BlockReason is model.BlockDrift when Status is DRIFT, empty otherwise.
	BlockReason model.BlockReason
}

// Drifted reports whether the deploy must block for drift.
func (r DriftReport) Drifted() bool { return r.Status == DriftStatusDrift }

// DetectDrift compares baseline (the last known good state, nil when there is
// none) with observed (AWS now).
func DetectDrift(baseline *model.Snapshot, observed model.Snapshot) DriftReport {
	if baseline == nil {
		return DriftReport{Status: DriftStatusNoBaseline}
	}
	keys := driftKeys(*baseline, observed)
	var rep DriftReport
	for _, k := range keys {
		b, bok := baseline.Functions[k]
		o, ook := observed.Functions[k]
		bExists, oExists := bok && b.Exists, ook && o.Exists
		if oExists && driftUnstable(o) {
			rep.Unstable = append(rep.Unstable, k)
			continue
		}
		switch {
		case !bExists && !oExists:
		case !bExists && oExists:
			rep.Unbaselined = append(rep.Unbaselined, k)
		case bExists && !oExists:
			rep.Drifts = append(rep.Drifts, Drift{Function: k, Field: "exists", Baseline: "true", Observed: "false"})
		default:
			rep.Drifts = append(rep.Drifts, driftFunction(k, b, o)...)
		}
	}
	switch {
	case len(rep.Unstable) > 0:
		rep.Status = DriftStatusUnstable
	case len(rep.Drifts) > 0:
		rep.Status = DriftStatusDrift
		rep.BlockReason = model.BlockDrift
	default:
		rep.Status = DriftStatusClean
	}
	return rep
}

func driftKeys(a, b model.Snapshot) []string {
	set := map[string]struct{}{}
	for k := range a.Functions {
		set[k] = struct{}{}
	}
	for k := range b.Functions {
		set[k] = struct{}{}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// driftUnstable: the function is mid-update or not Active. Empty values are
// taken as stable (older photos do not carry them).
func driftUnstable(f model.FunctionSnapshot) bool {
	return (f.State != "" && f.State != "Active") ||
		(f.LastUpdateStatus != "" && f.LastUpdateStatus != "Successful")
}

func driftFunction(key string, b, o model.FunctionSnapshot) []Drift {
	var out []Drift
	add := func(field, bv, ov string) {
		if bv != ov {
			out = append(out, Drift{Function: key, Field: field, Baseline: bv, Observed: ov})
		}
	}
	add("alias", driftAlias(b), driftAlias(o))
	add("alias.routing", driftRouting(b.AliasRouting), driftRouting(o.AliasRouting))
	add("code.publishedSha256", b.PublishedCodeSHA256, o.PublishedCodeSHA256)

	bp, op := b.Published, o.Published
	add("runtime", bp.Runtime, op.Runtime)
	add("handler", bp.Handler, op.Handler)
	add("memoryMb", strconv.Itoa(int(bp.MemoryMB)), strconv.Itoa(int(op.MemoryMB)))
	add("timeoutSec", strconv.Itoa(int(bp.TimeoutSec)), strconv.Itoa(int(op.TimeoutSec)))
	add("role", bp.Role, op.Role)
	add("snapStart", driftSnapStart(bp.SnapStart), driftSnapStart(op.SnapStart))
	add("layers", driftList(bp.Layers, false), driftList(op.Layers, false))
	add("architectures", driftList(bp.Architectures, true), driftList(op.Architectures, true))
	add("vpc.subnetIds", driftList(bp.VPCSubnetIDs, true), driftList(op.VPCSubnetIDs, true))
	add("vpc.securityGroupIds", driftList(bp.VPCSecurityGroupIDs, true), driftList(op.VPCSecurityGroupIDs, true))

	add("reservedConcurrency", driftInt(b.ReservedConcurrency), driftInt(o.ReservedConcurrency))
	add("provisionedConcurrency", driftInt(b.ProvisionedConcurrency), driftInt(o.ProvisionedConcurrency))

	out = append(out, driftMap(key, "env.", bp.Env, op.Env, true)...)
	out = append(out, driftMap(key, "asyncInvoke.", b.AsyncInvoke, o.AsyncInvoke, false)...)
	out = append(out, driftMap(key, "tags.", b.Tags, o.Tags, false)...)

	sort.SliceStable(out, func(i, j int) bool { return out[i].Field < out[j].Field })
	return out
}

func driftAlias(f model.FunctionSnapshot) string {
	if f.AliasName == "" {
		return driftAbsent
	}
	return f.AliasName
}

func driftRouting(m map[string]float64) string {
	if len(m) == 0 {
		return driftAbsent
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + strconv.FormatFloat(m[k], 'g', -1, 64)
	}
	return strings.Join(parts, ",")
}

func driftSnapStart(s string) string {
	if s == "" {
		return "None"
	}
	return s
}

func driftList(in []string, sorted bool) string {
	if len(in) == 0 {
		return "[]"
	}
	c := slices.Clone(in)
	if sorted {
		sort.Strings(c)
	}
	return "[" + strings.Join(c, ",") + "]"
}

func driftInt(p *int32) string {
	if p == nil {
		return driftUnset
	}
	return strconv.Itoa(int(*p))
}

// driftMap compares two maps key by key. A nil map and an empty one are equal.
// With sensitive the values are never copied into the result.
func driftMap(fn, prefix string, b, o map[string]string, sensitive bool) []Drift {
	set := map[string]struct{}{}
	for k := range b {
		set[k] = struct{}{}
	}
	for k := range o {
		set[k] = struct{}{}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []Drift
	for _, k := range keys {
		bv, bok := b[k]
		ov, ook := o[k]
		if bok && ook && bv == ov {
			continue
		}
		d := Drift{Function: fn, Field: prefix + k, Baseline: driftUnset, Observed: driftUnset, Sensitive: sensitive}
		switch {
		case sensitive:
			if bok {
				d.Baseline = driftHidden
			}
			if ook {
				d.Observed = driftHidden
			}
		default:
			if bok {
				d.Baseline = bv
			}
			if ook {
				d.Observed = ov
			}
		}
		out = append(out, d)
	}
	return out
}

// DriftError is returned by CheckDrift when AWS differs from the baseline.
// errors.Is(err, ErrDrift) is true.
type DriftError struct {
	Report DriftReport
}

// Is makes errors.Is(err, ErrDrift) true.
func (e *DriftError) Is(target error) bool { return target == ErrDrift }

// Error returns a readable summary: function, field, and the value it had and
// has now. Env values are never included. It ends with how to continue.
func (e *DriftError) Error() string {
	lines := []string{fmt.Sprintf("%s: %d field(s) changed outside draft-deploy since the last good state", ErrDrift, len(e.Report.Drifts))}
	for _, d := range e.Report.Drifts {
		switch {
		case d.Sensitive && d.Baseline != driftUnset && d.Observed != driftUnset:
			lines = append(lines, fmt.Sprintf("  %s: %s changed %s", d.Function, d.Field, driftHidden))
		case d.Sensitive && d.Observed == driftUnset:
			lines = append(lines, fmt.Sprintf("  %s: %s was removed %s", d.Function, d.Field, driftHidden))
		case d.Sensitive:
			lines = append(lines, fmt.Sprintf("  %s: %s was added %s", d.Function, d.Field, driftHidden))
		default:
			lines = append(lines, fmt.Sprintf("  %s: %s was %s, now %s", d.Function, d.Field, d.Baseline, d.Observed))
		}
	}
	lines = append(lines, `To continue: deploy --adopt-drift --reason "...", or run adopt and then deploy.`)
	return strings.Join(lines, "\n")
}

// UnstableError is returned by CheckDrift when a function was mid-update.
// errors.Is(err, ErrUnstableObservation) is true.
type UnstableError struct {
	Functions []string
}

// Is makes errors.Is(err, ErrUnstableObservation) true.
func (e *UnstableError) Is(target error) bool { return target == ErrUnstableObservation }

// Error lists the functions to wait for.
func (e *UnstableError) Error() string {
	return fmt.Sprintf("%s: function(s) %s are updating or not active; wait and observe again", ErrUnstableObservation, strings.Join(e.Functions, ", "))
}

// CheckDrift is the guard for the deploy path (G1, R5): nil when AWS matches
// the baseline; *DriftError (ErrDrift) on drift; *UnstableError
// (ErrUnstableObservation) when the observation cannot tell; ErrNoBaseline when
// baseline is nil (first deploy: onboarding creates baseline 1). Call it before
// any write to AWS.
func CheckDrift(baseline *model.Snapshot, observed model.Snapshot) error {
	rep := DetectDrift(baseline, observed)
	switch rep.Status {
	case DriftStatusNoBaseline:
		return ErrNoBaseline
	case DriftStatusUnstable:
		return &UnstableError{Functions: rep.Unstable}
	case DriftStatusDrift:
		return &DriftError{Report: rep}
	}
	return nil
}
