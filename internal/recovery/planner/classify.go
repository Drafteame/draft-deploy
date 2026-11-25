package planner

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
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
// observed function is in the middle of an update. The caller waits and
// observes again, or blocks.
var ErrClassifyUnstable = errors.New("classify: unstable observation")

// ClassifyUnstable describes one function whose observation is not stable.
type ClassifyUnstable struct {
	Key              string
	State            string
	LastUpdateStatus string
}

// ClassifyUnstableError lists every unstable function, sorted by key.
// Stable means State == "Active" and LastUpdateStatus is "Successful" (or
// empty, which Lambda leaves for a function never updated). InProgress and
// Failed updates, and any other State (Pending, Inactive, Failed), are not
// stable. The check covers every observed function that exists, including one
// about to be deleted. No plan is produced.
type ClassifyUnstableError struct{ Functions []ClassifyUnstable }

func (e *ClassifyUnstableError) Error() string {
	parts := make([]string, len(e.Functions))
	for i, f := range e.Functions {
		parts[i] = fmt.Sprintf("%s(state=%q lastUpdateStatus=%q)", f.Key, f.State, f.LastUpdateStatus)
	}
	return "classify: observation not stable: " + strings.Join(parts, ", ")
}

// Is makes errors.Is(err, ErrClassifyUnstable) work.
func (e *ClassifyUnstableError) Is(target error) bool { return target == ErrClassifyUnstable }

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
	// CodeChanged: desired ZipSHA256 differs from PublishedCodeSHA256.
	CodeChanged bool
	// ConfigFields: changed published-config fields, in a fixed order.
	ConfigFields []string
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

// Classify is pure: no AWS, no environment. See classifyPlan for the order.
func Classify(in ClassifyInput) (ClassifyResult, error) {
	var res ClassifyResult
	var unstable []ClassifyUnstable
	for _, key := range slices.Sorted(maps.Keys(in.Snapshot.Functions)) {
		o := in.Snapshot.Functions[key]
		if o.Exists && !classifyStable(o) {
			unstable = append(unstable, ClassifyUnstable{Key: key, State: o.State, LastUpdateStatus: o.LastUpdateStatus})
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
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		d, desired := in.Manifest.Functions[key]
		o, observed := in.Snapshot.Functions[key]
		switch {
		case !desired:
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

func classifyStable(o model.FunctionSnapshot) bool {
	return o.State == "Active" && (o.LastUpdateStatus == "" || o.LastUpdateStatus == "Successful")
}

func classifyExisting(key string, d model.ManifestFunction, o model.FunctionSnapshot) (ClassifyFunction, error) {
	f := ClassifyFunction{Key: key, Name: o.Name}
	// An empty published hash (no alias yet) cannot prove the code is current:
	// it counts as a change, so a version is published and the alias created.
	f.CodeChanged = o.PublishedCodeSHA256 == "" || !classifySameSHA(d.ZipSHA256, o.PublishedCodeSHA256)
	var err error
	if f.ConfigFields, err = classifyPublished(d, o.Published); err != nil {
		return f, err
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
// API and triggers are compared with AWS when the step runs. A function that
// publishes a version also gets PREFLIGHT before UPDATE_ALIAS, and an existing
// one VALIDATE_STAGE after it. Code and published config together need ONE
// version: UPDATE_CODE, UPDATE_PUBLISHED_CONFIG, PUBLISH_VERSION. Fields
// outside the version come after the alias, in a fixed order.
func classifyPlan(fns []ClassifyFunction) []ClassifyStep {
	var steps []ClassifyStep
	add := func(kind model.StepKind, fn, field string) {
		steps = append(steps, ClassifyStep{Number: int64(len(steps) + 1), Kind: kind, Function: fn, Field: field})
	}
	outOfVersion := func(f ClassifyFunction) {
		for _, field := range f.OutOfVersionFields {
			add(model.StepUpdateUnpublishedField, f.Key, field)
		}
	}
	add(model.StepEnsureIAM, "", "")
	for _, f := range fns {
		if f.Class != model.ClassCreate {
			continue
		}
		add(model.StepCreateFunction, f.Key, "")
		add(model.StepPublishVersion, f.Key, "")
		add(model.StepPreflight, f.Key, "")
		add(model.StepUpdateAlias, f.Key, "")
		outOfVersion(f)
	}
	for _, f := range fns {
		switch f.Class {
		case model.ClassCodeOnly, model.ClassConfigOnly, model.ClassCodeAndConfig:
		default:
			continue
		}
		if !f.OutOfVersionOnly {
			if f.CodeChanged {
				add(model.StepUpdateCode, f.Key, "")
			}
			if len(f.ConfigFields) > 0 {
				add(model.StepUpdatePublishedConfig, f.Key, "")
			}
			add(model.StepPublishVersion, f.Key, "")
			add(model.StepPreflight, f.Key, "")
			add(model.StepUpdateAlias, f.Key, "")
			add(model.StepValidateStage, f.Key, "")
		}
		outOfVersion(f)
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

// classifySameSHA compares two SHA-256 values that may be hex (prepare) or
// base64 (Lambda CodeSha256).
func classifySameSHA(a, b string) bool {
	x, y := classifyDecodeSHA(a), classifyDecodeSHA(b)
	if x == nil || y == nil {
		return a == b && a != ""
	}
	return bytes.Equal(x, y)
}

func classifyDecodeSHA(s string) []byte {
	if len(s) == 64 {
		if b, err := hex.DecodeString(s); err == nil {
			return b
		}
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == 32 {
		return b
	}
	return nil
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
// order. Normalizations: SnapStart "" == "None"; architecture empty (and
// absent) is x86_64, Lambda's default; layers keep their order; subnets and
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
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return nil, err
		}
	}
	return changed, nil
}

func classifyArchitectures(d model.ManifestFunction, o model.PublishedConfig, mark func(string, bool)) error {
	norm := func(a []string) string {
		if len(a) == 0 || a[0] == "" {
			return "x86_64"
		}
		return a[0]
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
