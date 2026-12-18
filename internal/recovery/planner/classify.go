package planner

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Keys of ManifestFunction.Config that Classify compares. The names are the
// ones prepare (P1) writes; handler, snapStart, tags and asyncInvoke are not
// written by P1 today and are compared only when present. A field that is
// absent or PRESERVE is not compared; REMOVE means "desired is empty".
const (
	ClassifyKeyRuntime             = "runtime"
	ClassifyKeyHandler             = "handler"
	ClassifyKeyMemory              = "memorySize"
	ClassifyKeyTimeout             = "timeout"
	ClassifyKeyLayers              = "layers"
	ClassifyKeyEnv                 = "environment"
	ClassifyKeySnapStart           = "snapStart"
	ClassifyKeyTracing             = "tracing" // Lambda TracingConfig mode: Active or PassThrough
	ClassifyKeyRole                = "role"
	ClassifyKeyArchitectures       = "architectures"
	ClassifyKeyArchitecture        = "architecture" // fallback when architectures is absent
	ClassifyKeyVPCSubnets          = "vpcSubnetIds"
	ClassifyKeyVPCSecurityGroups   = "vpcSecurityGroupIds"
	ClassifyKeyReservedConcurrency = "concurrency"
	ClassifyKeyProvisioned         = "provisionedConcurrency"
	ClassifyKeyAsyncInvoke         = "asyncInvoke" // keys as in observe.Async*
	ClassifyKeyDestinations        = "destinations"
	ClassifyKeyTags                = "tags"
)

// Names of the out-of-version fields, used in ClassifyStep.Field.
const (
	ClassifyFieldReserved    = "reservedConcurrency"
	ClassifyFieldProvisioned = "provisionedConcurrency"
	ClassifyFieldAsync       = "asyncInvoke"
	ClassifyFieldTags        = "tags"
)

// ErrClassifyInput is returned for input that cannot be classified: a desired
// function with no observation, or a SET field that still carries an
// unresolved reference.
var ErrClassifyInput = errors.New("classify: invalid input")

// ErrClassifyUnstable is returned (wrapped in *ClassifyUnstableError) when an
// observed function is in the middle of an update or failed one. Use
// ErrClassifyPending and ErrClassifyFailed to tell the two ways out apart.
var ErrClassifyUnstable = errors.New("classify: unstable observation")

// ErrClassifyPending: every unstable function is Pending or has an update
// InProgress. The caller waits (bounded, with backoff), observes again and calls
// Classify again; if the budget runs out it blocks the operation.
var ErrClassifyPending = errors.New("classify: observation pending, retry")

// ErrClassifyFailed: some function has State Failed, LastUpdateStatus Failed or
// a state this build does not know. Waiting does not help: the caller blocks.
var ErrClassifyFailed = errors.New("classify: function in failed or unknown state")

// ClassifyUnstable describes one function whose observation is not stable.
type ClassifyUnstable struct {
	Key              string
	State            string
	LastUpdateStatus string
	// Failed is true when waiting will not fix it (see ErrClassifyFailed).
	Failed bool
}

// ClassifyUnstableError lists every unstable function, sorted by key.
// Stable means State is Active or Inactive (a VPC function is reactivated by
// the update itself) and LastUpdateStatus is Successful or empty (Lambda leaves
// it empty for a function never updated). Pending and InProgress are
// retryable; Failed (either field) and any unknown value are not. Only a
// function that is in the manifest and exists is checked: a function about to
// be deleted needs no stability. No plan is produced.
type ClassifyUnstableError struct{ Functions []ClassifyUnstable }

// Retryable reports whether waiting and observing again can help: true only if
// no function is Failed.
func (e *ClassifyUnstableError) Retryable() bool {
	for _, f := range e.Functions {
		if f.Failed {
			return false
		}
	}
	return true
}

func (e *ClassifyUnstableError) Error() string {
	parts := make([]string, len(e.Functions))
	for i, f := range e.Functions {
		parts[i] = fmt.Sprintf("%s(state=%q lastUpdateStatus=%q)", f.Key, f.State, f.LastUpdateStatus)
	}
	return "classify: observation not stable: " + strings.Join(parts, ", ")
}

// Is matches ErrClassifyUnstable always, ErrClassifyPending when Retryable and
// ErrClassifyFailed otherwise.
func (e *ClassifyUnstableError) Is(target error) bool {
	switch target {
	case ErrClassifyUnstable:
		return true
	case ErrClassifyPending:
		return e.Retryable()
	case ErrClassifyFailed:
		return !e.Retryable()
	}
	return false
}

// ClassifyInput is what Classify needs. Manifest.Functions[k].Config must
// already have its ssm: references resolved by the caller (CONTRACTS,
// "Comparing desired with observed"). Snapshot must hold only the functions of
// the service (it is the list Classify may delete from).
type ClassifyInput struct {
	Manifest model.Manifest
	Snapshot model.Snapshot
}

// ClassifyFunction is the class of one function and why.
type ClassifyFunction struct {
	Key   string
	Name  string
	Class model.Classification
	// CodeChanged: desired ZipSHA256 differs from PublishedCodeSHA256, or the
	// architecture changed (ArchitectureChanged). Lambda changes the
	// architecture only through UpdateFunctionCode, so it plans UPDATE_CODE.
	CodeChanged         bool
	ArchitectureChanged bool
	// LatestCodeStale: the alias already serves the desired code but a version
	// is published and $LATEST holds other code (an earlier deploy that was
	// reverted left it there). It makes CodeChanged true so UPDATE_CODE rewrites
	// $LATEST before the publish.
	LatestCodeStale bool
	// ConfigFields: changed published-config fields, in a fixed order. When the
	// function publishes a version it also holds LatestOnlyFields: publishing
	// $LATEST as is would serve that configuration.
	ConfigFields []string
	// LatestOnlyFields: fields where $LATEST differs from the manifest but the
	// published version matches (someone changed $LATEST in the console or with
	// another tool). Field names only, never values. They are in ConfigFields
	// (so UPDATE_PUBLISHED_CONFIG rewrites $LATEST) when a version is published;
	// otherwise they are only reported.
	LatestOnlyFields []string
	// OutOfVersionFields: changed fields that need no new version.
	OutOfVersionFields []string
	// OutOfVersionOnly: only out-of-version fields changed. The class is
	// then CONFIG_ONLY (the enum has no class of its own for this case) and
	// the plan does not publish a version nor touch the alias.
	OutOfVersionOnly bool
}

// ClassifyStep is one planned step. Function is empty for global steps. Field
// is set on UPDATE_UNPUBLISHED_FIELD steps (ClassifyField*). Number is int64
// from 1, consecutive.
type ClassifyStep struct {
	Number   int64
	Kind     model.StepKind
	Function string
	Field    string
}

// ClassifyResult is the classification (sorted by key) and the ordered plan.
type ClassifyResult struct {
	Functions []ClassifyFunction
	Steps     []ClassifyStep
}

// Classify is pure: no AWS, no environment. It classifies every function and
// builds the plan (see classifyPlan for the order). It returns only NOOP,
// CODE_ONLY, CONFIG_ONLY, CODE_AND_CONFIG, CREATE and DELETE: DRIFT is computed
// by L3, and UNSUPPORTED_CHANGE is reserved for changes the MVP cannot do (none
// is defined today), so L2 never returns either.
//
// Manifest key -> Snapshot field (a field that is absent or PRESERVE is not
// compared; REMOVE compares against "empty"; only concurrency and tags REMOVE
// or SET-empty are expected from prepare, the rest are never removed, as main):
//
//	alias                   not compared (the alias step manages it)
//	architectures           Published.Architectures (see below); architecture is the fallback
//	runtime                 Published.Runtime
//	role                    Published.Role (name, path or ARN)
//	timeout                 Published.TimeoutSec
//	memorySize              Published.MemoryMB
//	environment             Published.Env (resolved by the caller; "ssm:" left -> ErrClassifyInput)
//	layers                  Published.Layers (order matters)
//	vpcSubnetIds            Published.VPCSubnetIDs (set)
//	vpcSecurityGroupIds     Published.VPCSecurityGroupIDs (set)
//	concurrency             ReservedConcurrency (out of version)
//	provisionedConcurrency  ProvisionedConcurrency (out of version)
//	destinations            AsyncInvoke["onSuccess"/"onFailure"] (out of version)
//	tags                    Tags, "aws:" tags ignored (out of version)
//	events                  not compared (SYNC_TRIGGERS covers it)
//	logRetentionDays        NOT COMPARED, never drift and never a step: it lives in the log
//	                        group, which the Snapshot does not hold. run applies it after the
//	                        deploy (best effort, like the non-recoverable deploy).
//	handler, snapStart, asyncInvoke
//	                        compared when present, but prepare does not emit them: inactive.
//
// Architecture: empty or anything but "x86_64" is arm64 (as the deployer). A
// change is a CODE change (UPDATE_CODE), because Lambda changes the
// architecture only with UpdateFunctionCode: CODE_ONLY, or CODE_AND_CONFIG if
// other published config also changes.
//
// A function that exists in the Snapshot and not in the manifest becomes DELETE
// only if its name starts with "<service>-<stage>-"; otherwise (or without
// Service and Stage) it returns ErrClassifyInput.
func Classify(in ClassifyInput) (ClassifyResult, error) {
	var res ClassifyResult
	var unstable []ClassifyUnstable
	for _, key := range slices.Sorted(maps.Keys(in.Snapshot.Functions)) {
		o := in.Snapshot.Functions[key]
		if _, desired := in.Manifest.Functions[key]; !desired || !o.Exists {
			continue
		}
		if u, bad := classifyUnstable(key, o); bad {
			unstable = append(unstable, u)
		}
	}
	if len(unstable) > 0 {
		return res, &ClassifyUnstableError{Functions: unstable}
	}

	keys := make(map[string]struct{})
	for k := range in.Manifest.Functions {
		keys[k] = struct{}{}
	}
	for k, o := range in.Snapshot.Functions {
		if o.Exists {
			keys[k] = struct{}{}
		}
	}
	prefix := in.Manifest.Service + "-" + in.Manifest.Stage + "-"
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		d, desired := in.Manifest.Functions[key]
		o, observed := in.Snapshot.Functions[key]
		switch {
		case !desired:
			if in.Manifest.Service == "" || in.Manifest.Stage == "" || !strings.HasPrefix(o.Name, prefix) {
				return ClassifyResult{}, fmt.Errorf("%w: refusing to delete %q (%q): not a function of %s", ErrClassifyInput, key, o.Name, strings.TrimSuffix(prefix, "-"))
			}
			res.Functions = append(res.Functions, ClassifyFunction{Key: key, Name: o.Name, Class: model.ClassDelete})
		case !observed:
			return ClassifyResult{}, fmt.Errorf("%w: function %q has no observation", ErrClassifyInput, key)
		case !o.Exists:
			f := ClassifyFunction{Key: key, Name: d.Name, Class: model.ClassCreate}
			var err error
			if f.OutOfVersionFields, err = classifyOutOfVersion(d, model.FunctionSnapshot{}); err != nil {
				return ClassifyResult{}, fmt.Errorf("function %q: %w", key, err)
			}
			res.Functions = append(res.Functions, f)
		default:
			f, err := classifyExisting(key, d, o)
			if err != nil {
				return ClassifyResult{}, fmt.Errorf("function %q: %w", key, err)
			}
			res.Functions = append(res.Functions, f)
		}
	}
	res.Steps = classifyPlan(res.Functions)
	return res, nil
}

func classifyUnstable(key string, o model.FunctionSnapshot) (ClassifyUnstable, bool) {
	u := ClassifyUnstable{Key: key, State: o.State, LastUpdateStatus: o.LastUpdateStatus}
	bad := false
	switch o.State {
	case "Active", "Inactive":
	case "Pending":
		bad = true
	default: // Failed or unknown
		bad, u.Failed = true, true
	}
	switch o.LastUpdateStatus {
	case "", "Successful":
	case "InProgress":
		bad = true
	default:
		bad, u.Failed = true, true
	}
	return u, bad
}

// classifyConfigOrder is the fixed order of ConfigFields (the order in which
// classifyPublished compares them).
var classifyConfigOrder = []string{
	ClassifyKeyRuntime, ClassifyKeyHandler, ClassifyKeyMemory, ClassifyKeyTimeout, ClassifyKeyLayers,
	ClassifyKeyEnv, ClassifyKeySnapStart, ClassifyKeyRole, ClassifyKeyArchitectures,
	ClassifyKeyVPCSubnets, ClassifyKeyVPCSecurityGroups, ClassifyKeyTracing,
}

// classifyHasLatest reports whether the snapshot carries the configuration of
// $LATEST. observe always fills it for an existing function; a snapshot built
// without it (zero value) is not compared, so it cannot flag every field.
func classifyHasLatest(c model.PublishedConfig) bool {
	return c.Runtime != "" || c.Handler != "" || c.MemoryMB != 0 || c.TimeoutSec != 0
}

func classifyExisting(key string, d model.ManifestFunction, o model.FunctionSnapshot) (ClassifyFunction, error) {
	f := ClassifyFunction{Key: key, Name: o.Name}
	// An empty published hash (no alias yet) cannot prove the code is current:
	// it counts as a change, so a version is published and the alias created.
	f.CodeChanged = o.PublishedCodeSHA256 == "" || !model.SameCodeSHA256(d.ZipSHA256, o.PublishedCodeSHA256)
	var err error
	if f.ConfigFields, err = classifyPublished(d, o.Published); err != nil {
		return f, err
	}
	// The publish snapshots $LATEST, so the manifest is also compared with it:
	// a $LATEST changed outside the deploy would otherwise be published as is.
	// When the function publishes nothing (same code, published config equal to
	// the manifest) the difference is only reported: a publish would return the
	// version the alias already serves and the alias move would fail.
	if classifyHasLatest(o.Latest) {
		latest, err := classifyPublished(d, o.Latest)
		if err != nil {
			return f, err
		}
		publishes := f.CodeChanged || len(f.ConfigFields) > 0
		for _, k := range latest {
			// Architecture only changes through UPDATE_CODE, which rewrites $LATEST.
			if k == ClassifyKeyArchitectures || slices.Contains(f.ConfigFields, k) {
				continue
			}
			f.LatestOnlyFields = append(f.LatestOnlyFields, k)
		}
		if publishes {
			f.ConfigFields = append(f.ConfigFields, f.LatestOnlyFields...)
		}
		order := func(k string) int { return slices.Index(classifyConfigOrder, k) }
		cmp := func(a, b string) int { return order(a) - order(b) }
		slices.SortFunc(f.ConfigFields, cmp)
		slices.SortFunc(f.LatestOnlyFields, cmp)
	}
	// A publish snapshots $LATEST, code included. The alias serving the desired
	// code does not prove $LATEST holds it: a revert moves the aliases and leaves
	// the code of the reverted deploy in $LATEST. Rewrite it before publishing. A
	// snapshot without the hash cannot prove it is stale.
	if !f.CodeChanged && len(f.ConfigFields) > 0 && o.CodeSHA256 != "" && !model.SameCodeSHA256(d.ZipSHA256, o.CodeSHA256) {
		f.CodeChanged, f.LatestCodeStale = true, true
	}
	if i := slices.Index(f.ConfigFields, ClassifyKeyArchitectures); i >= 0 {
		f.ConfigFields = slices.Delete(f.ConfigFields, i, i+1)
		f.ArchitectureChanged, f.CodeChanged = true, true
	}
	if f.OutOfVersionFields, err = classifyOutOfVersion(d, o); err != nil {
		return f, err
	}
	switch {
	case f.CodeChanged && len(f.ConfigFields) > 0:
		f.Class = model.ClassCodeAndConfig
	case f.CodeChanged:
		f.Class = model.ClassCodeOnly
	case len(f.ConfigFields) > 0:
		f.Class = model.ClassConfigOnly
	case len(f.OutOfVersionFields) > 0:
		f.Class, f.OutOfVersionOnly = model.ClassConfigOnly, true
	default:
		f.Class = model.ClassNoop
	}
	return f, nil
}

// classifyPlan builds the ordered steps. Global order, from the SPEC
// (#como paso 3-5, #abiertos "Abierto 2", CH-10.1):
//
//  1. ENSURE_IAM (permissions are only added, so they go first)
//  2. every CREATE function, by key
//  3. every existing function that changes, by key
//  4. RECONCILE_HTTP_API, SYNC_TRIGGERS (they point at the aliases)
//  5. VALIDATE_SERVICE
//  6. every DELETE_FUNCTION, by key: never before VALIDATE_SERVICE
//
// Global steps are always present, even if every function is NOOP: IAM, HTTP
// API and triggers are compared with AWS when the step runs.
//
// Per EXISTING function with a new version: UPDATE_CODE,
// UPDATE_PUBLISHED_CONFIG, reserved concurrency, async invoke and tags (as main
// does, before the version), PUBLISH_VERSION, PREFLIGHT, UPDATE_ALIAS,
// provisioned concurrency (it lives on the alias, and the validation waits for
// it to be ready), VALIDATE_STAGE. Code and published config together need ONE
// version.
//
// Per CREATE function: CREATE_FUNCTION, reserved concurrency and tags,
// PUBLISH_VERSION, PREFLIGHT, UPDATE_ALIAS, then provisioned concurrency and
// async invoke (both need the alias, which does not exist before), with no
// VALIDATE_STAGE (there is no previous version to compare with).
//
// A function that only changes out-of-version fields publishes nothing and does
// not touch the alias: its field steps, in the order reserved, async, tags,
// provisioned; and VALIDATE_STAGE only if provisioned changed (to wait for it).
func classifyPlan(fns []ClassifyFunction) []ClassifyStep {
	var steps []ClassifyStep
	add := func(kind model.StepKind, fn, field string) {
		steps = append(steps, ClassifyStep{Number: int64(len(steps) + 1), Kind: kind, Function: fn, Field: field})
	}
	// fields emits the out-of-version steps of a function that satisfy keep,
	// in the fixed field order.
	fields := func(f ClassifyFunction, keep func(field string) bool) {
		for _, field := range f.OutOfVersionFields {
			if keep(field) {
				add(model.StepUpdateUnpublishedField, f.Key, field)
			}
		}
	}
	// Provisioned concurrency lives on the alias. Async invoke config is
	// addressed by the alias qualifier. Both need the alias to exist, so for a
	// CREATE they go after UPDATE_ALIAS; reserved concurrency and tags use the
	// function and go before the version.
	onAlias := func(field string) bool { return field == ClassifyFieldProvisioned || field == ClassifyFieldAsync }
	beforeAlias := func(field string) bool { return !onAlias(field) }
	existingBefore := func(field string) bool { return field != ClassifyFieldProvisioned } // the alias already exists
	existingAfter := func(field string) bool { return field == ClassifyFieldProvisioned }
	add(model.StepEnsureIAM, "", "")
	for _, f := range fns {
		if f.Class != model.ClassCreate {
			continue
		}
		add(model.StepCreateFunction, f.Key, "")
		fields(f, beforeAlias)
		add(model.StepPublishVersion, f.Key, "")
		add(model.StepPreflight, f.Key, "")
		add(model.StepUpdateAlias, f.Key, "")
		fields(f, onAlias)
	}
	for _, f := range fns {
		switch f.Class {
		case model.ClassCodeOnly, model.ClassConfigOnly, model.ClassCodeAndConfig:
		default:
			continue
		}
		if f.OutOfVersionOnly {
			fields(f, existingBefore)
			fields(f, existingAfter)
			if slices.Contains(f.OutOfVersionFields, ClassifyFieldProvisioned) {
				add(model.StepValidateStage, f.Key, "")
			}
			continue
		}
		if f.CodeChanged {
			add(model.StepUpdateCode, f.Key, "")
		}
		if len(f.ConfigFields) > 0 {
			add(model.StepUpdatePublishedConfig, f.Key, "")
		}
		fields(f, existingBefore)
		add(model.StepPublishVersion, f.Key, "")
		add(model.StepPreflight, f.Key, "")
		add(model.StepUpdateAlias, f.Key, "")
		fields(f, existingAfter)
		add(model.StepValidateStage, f.Key, "")
	}
	add(model.StepReconcileHTTPAPI, "", "")
	add(model.StepSyncTriggers, "", "")
	add(model.StepValidateService, "", "")
	for _, f := range fns {
		if f.Class == model.ClassDelete {
			add(model.StepDeleteFunction, f.Key, "")
		}
	}
	return steps
}

// classifyValue returns the desired value of a field: present is false for an
// absent or PRESERVE field; REMOVE gives present with a nil value. The value is
// normalized through JSON so that Go values and decoded manifests compare the
// same (numbers become float64, slices []any, structs maps).
func classifyValue(cfg map[string]model.ManifestField, key string) (v any, present bool, err error) {
	f, ok := cfg[key]
	if !ok || f.Action == model.FieldPreserve {
		return nil, false, nil
	}
	if f.Action == model.FieldRemove {
		return nil, true, nil
	}
	if f.Value == nil {
		if f.Ref != "" {
			return nil, false, fmt.Errorf("%w: field %q has unresolved reference %q", ErrClassifyInput, key, f.Ref)
		}
		return nil, true, nil
	}
	raw, err := json.Marshal(f.Value)
	if err != nil {
		return nil, false, fmt.Errorf("%w: field %q: %v", ErrClassifyInput, key, err)
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false, fmt.Errorf("%w: field %q: %v", ErrClassifyInput, key, err)
	}
	return v, true, nil
}

func classifyString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	}
	return fmt.Sprint(v)
}

func classifyStrings(v any) ([]string, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			out[i] = classifyString(e)
		}
		return out, nil
	case string:
		return []string{x}, nil
	}
	return nil, fmt.Errorf("%w: expected a list, got %T", ErrClassifyInput, v)
}

func classifyStringMap(v any) (map[string]string, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case map[string]any:
		out := make(map[string]string, len(x))
		for k, e := range x {
			out[k] = classifyString(e)
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: expected a map, got %T", ErrClassifyInput, v)
}

func classifySameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

func classifySameMap(a, b map[string]string) bool {
	return len(a) == len(b) && (len(a) == 0 || maps.Equal(a, b))
}

// classifyPublished lists the published-config fields that differ, in a fixed
// order. Normalizations: SnapStart "" == "None"; architecture empty is arm64 like
// the deployer (a change is reported as ClassifyKeyArchitectures, which the
// caller turns into a code change); layers keep their order; subnets and
// security groups compare as sets; nil and empty collections are equal; a
// desired role may be a name or a path instead of an ARN (it matches an ARN
// ending in "/<role>").
func classifyPublished(d model.ManifestFunction, o model.PublishedConfig) ([]string, error) {
	var changed []string
	mark := func(name string, differs bool) {
		if differs {
			changed = append(changed, name)
		}
	}
	str := func(key, observed string, norm func(string) string) error {
		v, ok, err := classifyValue(d.Config, key)
		if err != nil || !ok {
			return err
		}
		want, have := classifyString(v), observed
		if norm != nil {
			want, have = norm(want), norm(have)
		}
		mark(key, want != have)
		return nil
	}
	num := func(key string, observed int32) error {
		v, ok, err := classifyValue(d.Config, key)
		if err != nil || !ok {
			return err
		}
		mark(key, classifyString(v) != strconv.Itoa(int(observed)) && !(v == nil && observed == 0))
		return nil
	}
	list := func(key string, observed []string, ordered bool) error {
		v, ok, err := classifyValue(d.Config, key)
		if err != nil || !ok {
			return err
		}
		want, err := classifyStrings(v)
		if err != nil {
			return fmt.Errorf("field %q: %w", key, err)
		}
		if ordered {
			mark(key, !slices.Equal(want, observed) && (len(want)+len(observed) > 0))
		} else {
			mark(key, !classifySameSet(want, observed))
		}
		return nil
	}
	snap := func(s string) string {
		if s == "None" {
			return ""
		}
		return s
	}
	steps := []func() error{
		func() error { return str(ClassifyKeyRuntime, o.Runtime, nil) },
		func() error { return str(ClassifyKeyHandler, o.Handler, nil) },
		func() error { return num(ClassifyKeyMemory, o.MemoryMB) },
		func() error { return num(ClassifyKeyTimeout, o.TimeoutSec) },
		func() error { return list(ClassifyKeyLayers, o.Layers, true) },
		func() error {
			v, ok, err := classifyValue(d.Config, ClassifyKeyEnv)
			if err != nil || !ok {
				return err
			}
			want, err := classifyStringMap(v)
			if err != nil {
				return fmt.Errorf("field %q: %w", ClassifyKeyEnv, err)
			}
			var unresolved []string
			for k, val := range want {
				if strings.HasPrefix(val, "ssm:") {
					unresolved = append(unresolved, k)
				}
			}
			if len(unresolved) > 0 {
				slices.Sort(unresolved)
				return fmt.Errorf("%w: environment variable(s) %s still hold an unresolved ssm: reference", ErrClassifyInput, strings.Join(unresolved, ", "))
			}
			mark(ClassifyKeyEnv, !classifySameMap(want, o.Env))
			return nil
		},
		func() error { return str(ClassifyKeySnapStart, o.SnapStart, snap) },
		func() error {
			v, ok, err := classifyValue(d.Config, ClassifyKeyRole)
			if err != nil || !ok {
				return err
			}
			want := classifyString(v)
			mark(ClassifyKeyRole, want != o.Role && !strings.HasSuffix(o.Role, "/"+strings.TrimPrefix(want, "/")))
			return nil
		},
		func() error { return classifyArchitectures(d, o, mark) },
		func() error { return list(ClassifyKeyVPCSubnets, o.VPCSubnetIDs, false) },
		func() error { return list(ClassifyKeyVPCSecurityGroups, o.VPCSecurityGroupIDs, false) },
		func() error { return str(ClassifyKeyTracing, o.Tracing, nil) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return nil, err
		}
	}
	return changed, nil
}

func classifyArchitectures(d model.ManifestFunction, o model.PublishedConfig, mark func(string, bool)) error {
	// Same rule as the deployer (archFromString): only the exact "x86_64" is
	// x86_64; empty or anything else is arm64.
	norm := func(a []string) string {
		if len(a) > 0 && a[0] == "x86_64" {
			return "x86_64"
		}
		return "arm64"
	}
	v, ok, err := classifyValue(d.Config, ClassifyKeyArchitectures)
	if err != nil {
		return err
	}
	var want []string
	if ok {
		if want, err = classifyStrings(v); err != nil {
			return fmt.Errorf("field %q: %w", ClassifyKeyArchitectures, err)
		}
	} else {
		v, ok, err = classifyValue(d.Config, ClassifyKeyArchitecture)
		if err != nil || !ok {
			return err
		}
		want = []string{classifyString(v)}
	}
	mark(ClassifyKeyArchitectures, norm(want) != norm(o.Architectures))
	return nil
}

// classifyOutOfVersion lists the changed out-of-version fields in a fixed
// order. An observed AWS-managed tag (prefix "aws:") is ignored. For a
// function that does not exist yet the observation is empty, so every desired
// field is a step.
func classifyOutOfVersion(d model.ManifestFunction, o model.FunctionSnapshot) ([]string, error) {
	var changed []string

	concurrency := func(key, field string, observed *int32) error {
		v, ok, err := classifyValue(d.Config, key)
		if err != nil || !ok {
			return err
		}
		switch {
		case v == nil:
			if observed != nil {
				changed = append(changed, field)
			}
		case observed == nil || classifyString(v) != strconv.Itoa(int(*observed)):
			changed = append(changed, field)
		}
		return nil
	}
	if err := concurrency(ClassifyKeyReservedConcurrency, ClassifyFieldReserved, o.ReservedConcurrency); err != nil {
		return nil, err
	}
	if err := concurrency(ClassifyKeyProvisioned, ClassifyFieldProvisioned, o.ProvisionedConcurrency); err != nil {
		return nil, err
	}

	asyncDiffers := false
	if v, ok, err := classifyValue(d.Config, ClassifyKeyAsyncInvoke); err != nil {
		return nil, err
	} else if ok {
		want, err := classifyStringMap(v)
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", ClassifyKeyAsyncInvoke, err)
		}
		asyncDiffers = !classifySameMap(want, o.AsyncInvoke)
	}
	if v, ok, err := classifyValue(d.Config, ClassifyKeyDestinations); err != nil {
		return nil, err
	} else if ok {
		want, err := classifyStringMap(v)
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", ClassifyKeyDestinations, err)
		}
		// Only the destinations are compared: retry and age belong to asyncInvoke.
		for _, k := range []string{"onSuccess", "onFailure"} {
			if want[k] != o.AsyncInvoke[k] {
				asyncDiffers = true
			}
		}
	}
	if asyncDiffers {
		changed = append(changed, ClassifyFieldAsync)
	}

	if v, ok, err := classifyValue(d.Config, ClassifyKeyTags); err != nil {
		return nil, err
	} else if ok {
		want, err := classifyStringMap(v)
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", ClassifyKeyTags, err)
		}
		have := make(map[string]string, len(o.Tags))
		for k, val := range o.Tags {
			if !strings.HasPrefix(k, "aws:") {
				have[k] = val
			}
		}
		if !classifySameMap(want, have) {
			changed = append(changed, ClassifyFieldTags)
		}
	}
	return changed, nil
}
