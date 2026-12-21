package planner

import (
	"errors"
	"fmt"
	"maps"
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
//	exists                      the function exists in AWS (see below)
//	alias, alias.routing        the live alias exists and where it points
//	code.publishedSha256        code of the version the alias points to
//	runtime, handler, memoryMb, timeoutSec, role, snapStart
//	layers                      compared IN ORDER (order matters in Lambda)
//	architectures               compared sorted
//	vpc.subnetIds, vpc.securityGroupIds   compared sorted
//	env.<NAME>                  variable added or removed (keys only; values are
//	                            never persisted, compared or reported)
//	env.values                  published RevisionId changed and no observable
//	                            field explains it (reason DriftReasonUnobservable)
//	ephemeralStorageMb, tracing, deadLetter, kmsKeyArn, fileSystemConfigs,
//	logging, vpc.ipv6AllowedForDualStack   only when the baseline is new format
//	asyncInvoke.<key>           per key
//	tags.<key>                  per key (a map); aws:* tags are ignored
//
// Reported as INFO, never as drift (DriftReport.Info): reservedConcurrency and
// provisionedConcurrency. Autoscaling and operators change them by design, and
// they live outside the published version, so a difference never blocks.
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
//	aws:* tags                  users cannot write them; AWS tools add them
//
// Existence. A function in the baseline as existing and absent now is drift
// (deleted by hand). A function that exists now and the baseline recorded as
// absent, or did not have at all, is drift too ("exists" false to true): it was
// created outside the flow, and L2 would plan its CREATE and fail in AWS in the
// middle of the deploy. The legitimate case (a previous deploy created it and
// closed) already comes with the baseline updated, so it is not a false
// positive. A function absent in both is not drift. DriftReport.Unbaselined
// holds only what cannot be judged: functions that exist now, are not in the
// baseline and are unstable (their state is not reliable yet).
//
// Observed set. The caller must observe the UNION of the baseline functions and
// the desired ones. A function in the baseline with Exists=true that is
// missing from observed.Functions was not observed (it is not "deleted by
// hand", which observe reports as an entry with Exists=false): DetectDrift
// reports it as ErrNotObserved instead of guessing.
//
// Stability. Observation of a function is retryable while State is Pending or
// LastUpdateStatus is InProgress, and terminal when State or LastUpdateStatus
// is Failed, State is empty or any value is unknown. Active and Inactive are
// stable (an idle function in a VPC is Inactive and UpdateFunctionCode
// reactivates it). An empty LastUpdateStatus is stable. Drift found in the
// other functions is kept in the report, never hidden by an unstable one.
//
// Known limits. L3 compares the published version the alias points to, not
// $LATEST: after a rollback $LATEST may hold the failed code and the next
// deploy fixes it before publishing, so comparing it would block the very
// deploy that corrects it. A manual edit of $LATEST configuration that the plan
// does not overwrite is a known limitation, covered by the verification after
// publish (X3/X2). L3 does not cover permissions, triggers, event source
// mappings or the HTTP API stage; idempotent steps cover them (SPEC open
// question 2). L3 does not know whether the service is new: ErrNoBaseline on a
// service that is NOT new must be a hard error of G1. And the console test
// proves the order structurally (observe takes a read-only client and
// CheckDrift is pure): G1 must repeat an equivalent test over its own call
// order.

// Errors for the drift guard; use errors.Is.
var (
	// ErrDrift means AWS differs from the baseline. Use errors.As with *DriftError.
	ErrDrift = errors.New("drift against the baseline")
	// ErrNoBaseline means there is no baseline to compare with (first deploy).
	ErrNoBaseline = errors.New("no baseline to compare with")
	// ErrUnstableObservation means a function was mid-update or failed when
	// observed, so neither drift nor its absence can be asserted for it. It is
	// the general sentinel of ErrUnstableRetryable and ErrUnstableTerminal.
	ErrUnstableObservation = errors.New("observation not stable")
	// ErrUnstableRetryable: every unstable function is Pending or InProgress;
	// wait and observe again.
	ErrUnstableRetryable = fmt.Errorf("%w: retryable", ErrUnstableObservation)
	// ErrUnstableTerminal: some function is Failed, has no State or an unknown
	// one; waiting will not fix it.
	ErrUnstableTerminal = fmt.Errorf("%w: terminal", ErrUnstableObservation)
	// ErrNotObserved means a function of the baseline was not in the
	// observation (a contract error of the caller, not drift).
	ErrNotObserved = errors.New("baseline function not observed")
)

// DriftStatus is the outcome of a comparison. The zero value is not valid.
type DriftStatus string

// Drift statuses.
const (
	DriftStatusClean       DriftStatus = "CLEAN"        // compared, nothing changed
	DriftStatusDrift       DriftStatus = "DRIFT"        // someone changed something
	DriftStatusNoBaseline  DriftStatus = "NO_BASELINE"  // nothing to compare with
	DriftStatusUnstable    DriftStatus = "UNSTABLE"     // observation mid-update or failed
	DriftStatusNotObserved DriftStatus = "NOT_OBSERVED" // a baseline function was not observed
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
	// Reason is set when the drift has no observable field behind it; it is
	// printed instead of the field.
	Reason string
}

// DriftReport is the result of DetectDrift.
type DriftReport struct {
	Status DriftStatus
	// Drifts is sorted by function key, then field. It is filled even when the
	// status is UNSTABLE (drift of the stable functions).
	Drifts []Drift
	// Retryable lists function keys that are Pending or InProgress, sorted.
	Retryable []string
	// Terminal lists function keys that are Failed or in an unknown state, sorted.
	Terminal []string
	// Unbaselined lists unstable functions that exist now and are not in the
	// baseline: they cannot be judged. Sorted.
	Unbaselined []string
	// NotObserved lists baseline functions missing from the observation, sorted.
	NotObserved []string
	// BlockReason is model.BlockDrift when there is drift, empty otherwise.
	BlockReason model.BlockReason
	// Leftovers lists functions that exist now, the baseline has as absent, and a
	// FAILED or ROLLED_BACK operation of this service created: what that operation
	// left behind, not a change made outside the flow. They never block. Filled by
	// SplitLeftovers; DetectDrift alone reports them as Drifts ("exists" false to true).
	Leftovers []Drift
	// Info lists differences that are NOT drift (concurrency changed by
	// autoscaling or by hand). They never block and never change Status. Sorted
	// by function key, then field. Numbers only: nothing sensitive.
	Info []DriftInfo
}

// DriftInfo is one informational difference between the baseline and AWS now.
type DriftInfo struct {
	Function string // function key
	Field    string // reservedConcurrency or provisionedConcurrency
	Baseline string // number, or (unset)
	Observed string // number, or (unset)
}

// Drifted reports whether the report holds drift (also under an unstable status).
func (r DriftReport) Drifted() bool { return len(r.Drifts) > 0 }

// DetectDrift compares baseline (the last known good state, nil when there is
// none) with observed (AWS now).
func DetectDrift(baseline *model.Snapshot, observed model.Snapshot) DriftReport {
	if baseline == nil {
		return DriftReport{Status: DriftStatusNoBaseline}
	}
	var rep DriftReport
	for _, k := range driftKeys(*baseline, observed) {
		b, bok := baseline.Functions[k]
		o, ook := observed.Functions[k]
		bExists, oExists := bok && b.Exists, ook && o.Exists
		if bExists && !ook {
			rep.NotObserved = append(rep.NotObserved, k)
			continue
		}
		if oExists {
			switch driftStability(o) {
			case driftRetryable:
				rep.Retryable = append(rep.Retryable, k)
				if !bExists {
					rep.Unbaselined = append(rep.Unbaselined, k)
				}
				continue
			case driftTerminal:
				rep.Terminal = append(rep.Terminal, k)
				if !bExists {
					rep.Unbaselined = append(rep.Unbaselined, k)
				}
				continue
			}
		}
		switch {
		case !bExists && !oExists:
		case !bExists && oExists:
			rep.Drifts = append(rep.Drifts, Drift{Function: k, Field: "exists", Baseline: "false", Observed: "true"})
		case bExists && !oExists:
			rep.Drifts = append(rep.Drifts, Drift{Function: k, Field: "exists", Baseline: "true", Observed: "false"})
		default:
			rep.Drifts = append(rep.Drifts, driftFunction(k, b, o)...)
			rep.Info = append(rep.Info, driftConcurrencyInfo(k, b, o)...)
		}
	}
	rep.settle()
	return rep
}

// settle derives BlockReason and Status from the lists.
func (r *DriftReport) settle() {
	r.BlockReason = ""
	if len(r.Drifts) > 0 {
		r.BlockReason = model.BlockDrift
	}
	switch {
	case len(r.NotObserved) > 0:
		r.Status = DriftStatusNotObserved
	case len(r.Retryable) > 0 || len(r.Terminal) > 0:
		r.Status = DriftStatusUnstable
	case len(r.Drifts) > 0:
		r.Status = DriftStatusDrift
	default:
		r.Status = DriftStatusClean
	}
}

// SplitLeftovers moves the "exists" false to true drifts of the functions for which
// leftover returns true (a function a FAILED or ROLLED_BACK operation of this service
// created) from Drifts to Leftovers, and settles BlockReason and Status again. Any
// other drift of those functions, and every other function, stays as it was.
func (r DriftReport) SplitLeftovers(leftover func(function string) bool) DriftReport {
	var keep []Drift
	for _, d := range r.Drifts {
		if d.Field == "exists" && d.Baseline == "false" && d.Observed == "true" && leftover(d.Function) {
			r.Leftovers = append(r.Leftovers, d)
			continue
		}
		keep = append(keep, d)
	}
	r.Drifts = keep
	r.settle()
	return r
}

type driftStable int

const (
	driftIsStable driftStable = iota
	driftRetryable
	driftTerminal
)

// driftStability classifies one existing function (see "Stability" above).
func driftStability(f model.FunctionSnapshot) driftStable {
	switch {
	case f.State == "Failed", f.LastUpdateStatus == "Failed":
		return driftTerminal
	case f.State == "Pending", f.LastUpdateStatus == "InProgress":
		return driftRetryable
	}
	switch f.State {
	case "Active", "Inactive":
	default: // empty or unknown
		return driftTerminal
	}
	switch f.LastUpdateStatus {
	case "", "Successful":
		return driftIsStable
	}
	return driftTerminal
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

	if driftEnvComparable(b) {
		out = append(out, driftEnvKeys(key, bp, op)...)
	}
	out = append(out, driftNewFields(key, b, o)...)
	out = append(out, driftMap(key, "asyncInvoke.", b.AsyncInvoke, o.AsyncInvoke, false, false)...)
	out = append(out, driftMap(key, "tags.", b.Tags, o.Tags, false, true)...)

	// A changed RevisionId of the published configuration that nothing above
	// explains is a change we cannot observe (env values): drift. When an
	// observable field explains it, only that field is reported.
	//
	// Exception: the alias serves the SAME version number as the baseline. A
	// published version is immutable (code and env cannot change), and AWS moves
	// its RevisionId on metadata only (provisioned concurrency on the alias,
	// qualified permissions; measured against AWS). An env VALUE change can only
	// come from a DIFFERENT version, which already shows as alias.routing drift.
	if len(out) == 0 && driftRevisionChanged(b, o) && !driftSameVersion(b, o) {
		out = append(out, Drift{Function: key, Field: "env.values", Baseline: driftHidden, Observed: driftHidden, Sensitive: true, Reason: DriftReasonUnobservable})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Field < out[j].Field })
	return out
}

// DriftReasonUnobservable is the reason of a RevisionId change that no
// observable field explains.
const DriftReasonUnobservable = "revision changed: unobservable change (env values?)"

// driftEnvComparable: the baseline carries env keys (new format). A baseline
// without EnvKeys and RevisionID is NOT comparable in them (CONTRACTS,
// "Política de env en el baseline"); nothing is reported from their absence.
func driftEnvComparable(b model.FunctionSnapshot) bool {
	return b.Published.RevisionID != "" || len(b.Published.EnvKeys) > 0
}

// driftSameVersion: the alias serves the same version number in both photos.
// The number is the key of AliasRouting (version -> weight; the baseline has no
// other field with it), and only a numeric one: $LATEST is mutable. An empty
// routing on either side means the number is unknown, so it is NOT the same version (stays as before: drift).
func driftSameVersion(b, o model.FunctionSnapshot) bool {
	if len(b.AliasRouting) == 0 || !maps.Equal(b.AliasRouting, o.AliasRouting) {
		return false
	}
	// $LATEST (or any non-numeric key) is not an immutable published version.
	for v := range b.AliasRouting {
		if _, err := strconv.ParseUint(v, 10, 64); err != nil {
			return false
		}
	}
	return true
}

// driftConcurrencyInfo reports reserved and provisioned concurrency differences
// as info (not drift).
func driftConcurrencyInfo(key string, b, o model.FunctionSnapshot) []DriftInfo {
	var out []DriftInfo
	add := func(field string, bv, ov *int32) {
		if driftInt(bv) != driftInt(ov) {
			out = append(out, DriftInfo{Function: key, Field: field, Baseline: driftInt(bv), Observed: driftInt(ov)})
		}
	}
	add("provisionedConcurrency", b.ProvisionedConcurrency, o.ProvisionedConcurrency)
	add("reservedConcurrency", b.ReservedConcurrency, o.ReservedConcurrency)
	return out
}

func driftRevisionChanged(b, o model.FunctionSnapshot) bool {
	return b.Published.RevisionID != "" && o.Published.RevisionID != "" && b.Published.RevisionID != o.Published.RevisionID
}

// driftEnvNames returns the variable names: EnvKeys when set, else the keys of
// Env (a snapshot that L1 has not filled with EnvKeys yet). Values are never read.
func driftEnvNames(p model.PublishedConfig) map[string]struct{} {
	set := map[string]struct{}{}
	if len(p.EnvKeys) > 0 {
		for _, k := range p.EnvKeys {
			set[k] = struct{}{}
		}
		return set
	}
	for k := range p.Env {
		set[k] = struct{}{}
	}
	return set
}

// driftEnvKeys reports variables added or removed. Values are never compared.
func driftEnvKeys(fn string, b, o model.PublishedConfig) []Drift {
	bs, ns := driftEnvNames(b), driftEnvNames(o)
	var names []string
	for k := range bs {
		if _, ok := ns[k]; !ok {
			names = append(names, k)
		}
	}
	for k := range ns {
		if _, ok := bs[k]; !ok {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	var out []Drift
	for _, k := range names {
		d := Drift{Function: fn, Field: "env." + k, Baseline: driftUnset, Observed: driftUnset, Sensitive: true}
		if _, ok := bs[k]; ok {
			d.Baseline = driftHidden
		} else {
			d.Observed = driftHidden
		}
		out = append(out, d)
	}
	return out
}

// driftNewFields compares the contract-9 fields. A baseline without any of the
// new-format markers (published RevisionID or per-version hashes) predates
// them and is NOT comparable in these fields.
func driftNewFields(key string, b, o model.FunctionSnapshot) []Drift {
	if b.Published.RevisionID == "" && len(b.VersionCodeSHA256) == 0 {
		return nil
	}
	var out []Drift
	add := func(field, bv, ov string) {
		if bv != ov {
			out = append(out, Drift{Function: key, Field: field, Baseline: bv, Observed: ov})
		}
	}
	bp, op := b.Published, o.Published
	add("ephemeralStorageMb", strconv.Itoa(int(driftEphemeral(bp.EphemeralStorageMB))), strconv.Itoa(int(driftEphemeral(op.EphemeralStorageMB))))
	add("tracing", driftTracing(bp.Tracing), driftTracing(op.Tracing))
	add("deadLetter", bp.DeadLetter, op.DeadLetter)
	add("kmsKeyArn", bp.KMSKeyArn, op.KMSKeyArn)
	add("vpc.ipv6AllowedForDualStack", strconv.FormatBool(bp.VPCIPv6AllowedForDualStack), strconv.FormatBool(op.VPCIPv6AllowedForDualStack))
	add("fileSystemConfigs", driftFileSystems(bp.FileSystemConfigs), driftFileSystems(op.FileSystemConfigs))
	add("logging", driftLogging(bp.Logging), driftLogging(op.Logging))
	return out
}

func driftFileSystems(in []model.FileSystemConfig) string {
	parts := make([]string, len(in))
	for i, f := range in {
		parts[i] = f.ARN + "@" + f.LocalMountPath
	}
	sort.Strings(parts)
	return "[" + strings.Join(parts, ",") + "]"
}

// AWS defaults, applied on both sides: a field a producer left empty means the
// default (L1 configFrom normalizes the same way), so an unset value never
// reads as a change against its default. SnapStart "" is None (driftSnapStart).

func driftEphemeral(mb int32) int32 {
	if mb == 0 {
		return 512
	}
	return mb
}

func driftTracing(s string) string {
	if s == "" {
		return "PassThrough"
	}
	return s
}

// driftLogging: nil and an empty format are the default (Text).
func driftLogging(l *model.LoggingConfig) string {
	if l == nil {
		l = &model.LoggingConfig{}
	}
	if l.LogFormat == "" {
		c := *l
		c.LogFormat = "Text"
		l = &c
	}
	return fmt.Sprintf("format=%s group=%s app=%s system=%s", l.LogFormat, l.LogGroup, l.ApplicationLogLevel, l.SystemLogLevel)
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
func driftMap(fn, prefix string, b, o map[string]string, sensitive, ignoreAWSTags bool) []Drift {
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
		if ignoreAWSTags && strings.HasPrefix(k, "aws:") {
			continue
		}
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

// driftLines renders the drifts of a report, one line each. Env values are
// never included.
func driftLines(r DriftReport) []string {
	var lines []string
	for _, d := range r.Drifts {
		switch {
		case d.Reason != "":
			lines = append(lines, fmt.Sprintf("  %s: %s", d.Function, d.Reason))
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
	return lines
}

// driftValueMax bounds a value in a one-line summary (a code hash is 44 characters).
const driftValueMax = 16

func driftShort(v string) string {
	r := []rune(v)
	if len(r) <= driftValueMax {
		return v
	}
	return string(r[:driftValueMax]) + "…"
}

// driftOne is one drift in a few words: field, old value and new value (env values never).
func driftOne(d Drift) string {
	switch {
	case d.Reason != "":
		return d.Reason
	case d.Sensitive:
		return d.Field + " changed " + driftHidden
	}
	return fmt.Sprintf("%s %s → %s", d.Field, driftShort(d.Baseline), driftShort(d.Observed))
}

// Summary is the drift on ONE line for the outcome and the ledger: how many fields changed and the first ones with their function,
// field, old and new value (`2 field(s) changed outside draft-deploy: launchgame alias.routing 1331=1 → 1332=1; launchgame
// code.publishedSha256 gUQJfzy/2VjwbFut… → UWnhe2i6ButYN3uo…`). Bounded: at most 3 fields, then "and N more".
func (e *DriftError) Summary() string {
	ds := e.Report.Drifts
	parts := make([]string, 0, 3)
	for i, d := range ds {
		if i == 3 {
			break
		}
		parts = append(parts, d.Function+" "+driftOne(d))
	}
	line := fmt.Sprintf("%d field(s) changed outside draft-deploy: %s", len(ds), strings.Join(parts, "; "))
	if len(ds) > 3 {
		line += fmt.Sprintf("; and %d more", len(ds)-3)
	}
	return line
}

// FirstFunction is the function of the first drift ("" when there is none).
func (e *DriftError) FirstFunction() string {
	if len(e.Report.Drifts) == 0 {
		return ""
	}
	return e.Report.Drifts[0].Function
}

const driftHowTo = `To continue: run adopt with a --reason and deploy again. (deploy --adopt-drift --reason adopts a drift in the same run only while the service is not blocked yet.)`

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
	lines = append(lines, driftLines(e.Report)...)
	lines = append(lines, driftHowTo)
	return strings.Join(lines, "\n")
}

// UnstableError is returned by CheckDrift when a function was mid-update or
// failed. It carries the whole Report, so the drift already found in the other
// functions is not lost. errors.Is matches ErrUnstableObservation, and
// ErrUnstableRetryable or ErrUnstableTerminal by category; it also matches
// ErrDrift when the report holds drift.
type UnstableError struct {
	Report DriftReport
}

// Retryable is true when waiting and observing again can help: no function is
// terminal.
func (e *UnstableError) Retryable() bool { return len(e.Report.Terminal) == 0 }

// Is implements errors.Is for the sentinels above.
func (e *UnstableError) Is(target error) bool {
	switch target {
	case ErrUnstableObservation:
		return true
	case ErrUnstableRetryable:
		return e.Retryable()
	case ErrUnstableTerminal:
		return !e.Retryable()
	case ErrDrift:
		return e.Report.Drifted()
	}
	return false
}

// Error lists the functions to wait for or fix, and the drift found.
func (e *UnstableError) Error() string {
	var lines []string
	if len(e.Report.Terminal) > 0 {
		lines = append(lines, fmt.Sprintf("%s: function(s) %s failed or are in an unknown state; waiting will not fix it", ErrUnstableTerminal, strings.Join(e.Report.Terminal, ", ")))
	}
	if len(e.Report.Retryable) > 0 {
		lines = append(lines, fmt.Sprintf("%s: function(s) %s are updating; wait and observe again", ErrUnstableRetryable, strings.Join(e.Report.Retryable, ", ")))
	}
	if e.Report.Drifted() {
		lines = append(lines, fmt.Sprintf("%s: %d field(s) changed outside draft-deploy in the other functions", ErrDrift, len(e.Report.Drifts)))
		lines = append(lines, driftLines(e.Report)...)
		lines = append(lines, driftHowTo)
	}
	return strings.Join(lines, "\n")
}

// NotObservedError is returned by CheckDrift when baseline functions are not in
// the observation. errors.Is(err, ErrNotObserved) is true.
type NotObservedError struct {
	Functions []string
}

// Is makes errors.Is(err, ErrNotObserved) true.
func (e *NotObservedError) Is(target error) bool { return target == ErrNotObserved }

// Error names the functions; the caller must observe baseline plus desired.
func (e *NotObservedError) Error() string {
	return fmt.Sprintf("%s: %s (observe the union of baseline and desired functions)", ErrNotObserved, strings.Join(e.Functions, ", "))
}

// CheckDrift is the guard for the deploy path (G1, R5): nil when AWS matches
// the baseline; *DriftError (ErrDrift) on drift; *UnstableError
// (ErrUnstableObservation) when a function is mid-update or failed (it carries
// the drift already found); *NotObservedError (ErrNotObserved) when a baseline
// function was not observed; ErrNoBaseline when baseline is nil (first deploy:
// onboarding creates baseline 1). Call it before any write to AWS. The
// DriftReport.Unbaselined list is only reachable through DetectDrift and the
// UnstableError report.
func CheckDrift(baseline *model.Snapshot, observed model.Snapshot) error {
	rep := DetectDrift(baseline, observed)
	switch rep.Status {
	case DriftStatusNoBaseline:
		return ErrNoBaseline
	case DriftStatusNotObserved:
		return &NotObservedError{Functions: rep.NotObserved}
	case DriftStatusUnstable:
		return &UnstableError{Report: rep}
	case DriftStatusDrift:
		return &DriftError{Report: rep}
	}
	return nil
}
