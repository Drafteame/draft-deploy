package planner

import (
	"slices"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// classifyLatestObserved is an existing function whose $LATEST equals its published
// version (what a normal service looks like), with mut applied to $LATEST only.
func classifyLatestObserved(mut func(*model.PublishedConfig)) model.FunctionSnapshot {
	o := classifyBaseObserved()
	o.Latest = o.Published
	o.Latest.Layers = slices.Clone(o.Published.Layers)
	o.Latest.VPCSubnetIDs = slices.Clone(o.Published.VPCSubnetIDs)
	o.Latest.VPCSecurityGroupIDs = slices.Clone(o.Published.VPCSecurityGroupIDs)
	o.Latest.Env = map[string]string{}
	for k, v := range o.Published.Env {
		o.Latest.Env[k] = v
	}
	if mut != nil {
		mut(&o.Latest)
	}
	return o
}

func classifyFunctionOf(t *testing.T, res ClassifyResult, key string) ClassifyFunction {
	t.Helper()
	for _, f := range res.Functions {
		if f.Key == key {
			return f
		}
	}
	t.Fatalf("function %q not classified", key)
	return ClassifyFunction{}
}

var classifyConfigPlan = []model.StepKind{
	model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage,
}

// $LATEST changed outside the deploy and the code changes: the manifest is
// compared with $LATEST too, so the config is rewritten before the publish.
func TestClassifyLatestFieldDiffersFromManifest(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		field string
		mut   func(*model.PublishedConfig)
	}{
		"runtime":       {ClassifyKeyRuntime, func(c *model.PublishedConfig) { c.Runtime = "go1.x" }},
		"handler":       {ClassifyKeyHandler, func(c *model.PublishedConfig) { c.Handler = "main" }},
		"memory":        {ClassifyKeyMemory, func(c *model.PublishedConfig) { c.MemoryMB = 512 }},
		"timeout":       {ClassifyKeyTimeout, func(c *model.PublishedConfig) { c.TimeoutSec = 60 }},
		"layers":        {ClassifyKeyLayers, func(c *model.PublishedConfig) { c.Layers = []string{"arn:l:1"} }},
		"env":           {ClassifyKeyEnv, func(c *model.PublishedConfig) { c.Env["A"] = "changed" }},
		"snapstart":     {ClassifyKeySnapStart, func(c *model.PublishedConfig) { c.SnapStart = "PublishedVersions" }},
		"role":          {ClassifyKeyRole, func(c *model.PublishedConfig) { c.Role = "arn:aws:iam::1:role/other" }},
		"vpc subnets":   {ClassifyKeyVPCSubnets, func(c *model.PublishedConfig) { c.VPCSubnetIDs = []string{"s-9"} }},
		"vpc sec group": {ClassifyKeyVPCSecurityGroups, func(c *model.PublishedConfig) { c.VPCSecurityGroupIDs = []string{"g-9"} }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := classifyOne(t, classifyDesired("code-2", nil), classifyLatestObserved(tc.mut))
			f := classifyFunctionOf(t, res, "a")
			if f.Class != model.ClassCodeAndConfig {
				t.Fatalf("class = %s, want CODE_AND_CONFIG", f.Class)
			}
			if !slices.Equal(f.ConfigFields, []string{tc.field}) || !slices.Equal(f.LatestOnlyFields, []string{tc.field}) {
				t.Fatalf("fields = %v / latest-only %v, want [%s]", f.ConfigFields, f.LatestOnlyFields, tc.field)
			}
			classifyWantKinds(t, classifyKinds(res, "a"), classifyConfigPlan)
		})
	}
}

// Same code and the published version matches the manifest: nothing is
// published (a publish would return the version the alias serves and the alias
// move would fail), so the difference is only reported.
func TestClassifyLatestDifferenceWithoutPublishIsOnlyReported(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", nil), classifyLatestObserved(func(c *model.PublishedConfig) { c.MemoryMB = 512 }))
	f := classifyFunctionOf(t, res, "a")
	if f.Class != model.ClassNoop || len(f.ConfigFields) != 0 || !slices.Equal(f.LatestOnlyFields, []string{ClassifyKeyMemory}) {
		t.Fatalf("%+v, want NOOP, no config fields, latest-only [memorySize]", f)
	}
	if k := classifyKinds(res, "a"); len(k) != 0 {
		t.Fatalf("steps = %v, want none", k)
	}
}

// $LATEST equals the manifest: no extra step, no extra version, plans unchanged.
func TestClassifyLatestEqualsManifestAddsNothing(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", nil), classifyLatestObserved(nil))
	f := classifyFunctionOf(t, res, "a")
	if f.Class != model.ClassNoop || len(f.ConfigFields) != 0 || len(f.LatestOnlyFields) != 0 {
		t.Fatalf("%+v, want NOOP with no config fields", f)
	}
	if k := classifyKinds(res, "a"); len(k) != 0 {
		t.Fatalf("steps = %v, want none", k)
	}
	// Code-only change with a matching $LATEST: the plan is the code-only plan.
	res = classifyOne(t, classifyDesired("code-2", nil), classifyLatestObserved(nil))
	classifyWantKinds(t, classifyKinds(res, "a"), []model.StepKind{
		model.StepUpdateCode, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage,
	})
}

// A snapshot without $LATEST (zero value) is not compared: the plan is the one
// built from the published version alone.
func TestClassifyWithoutLatestIsComparedOnlyWithPublished(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		code      string
		wantClass model.Classification
		wantKinds []model.StepKind
	}{
		"same code":    {"code-1", model.ClassNoop, nil},
		"changed code": {"code-2", model.ClassCodeOnly, []model.StepKind{model.StepUpdateCode, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := classifyOne(t, classifyDesired(tc.code, nil), classifyBaseObserved())
			f := classifyFunctionOf(t, res, "a")
			if f.Class != tc.wantClass {
				t.Fatalf("class = %s, want %s", f.Class, tc.wantClass)
			}
			// The zero $LATEST is not compared with the manifest: it would differ in every field.
			if len(f.LatestOnlyFields) != 0 || len(f.ConfigFields) != 0 {
				t.Fatalf("latest-only %v, config %v, want none: a snapshot with no $LATEST has no differences to report", f.LatestOnlyFields, f.ConfigFields)
			}
			classifyWantKinds(t, classifyKinds(res, "a"), tc.wantKinds)
		})
	}
}

// Code changed and $LATEST differs in several fields: one version, one config
// step, the fields in the fixed order and only the $LATEST-only ones reported.
func TestClassifyLatestMultipleFieldsWithCodeChange(t *testing.T) {
	t.Parallel()
	o := classifyLatestObserved(func(c *model.PublishedConfig) {
		c.TimeoutSec, c.MemoryMB, c.Env["A"] = 99, 1024, "x"
	})
	// The published version also differs in memory: not a $LATEST-only field.
	o.Published.MemoryMB = 1
	res := classifyOne(t, classifyDesired("code-2", nil), o)
	f := classifyFunctionOf(t, res, "a")
	if f.Class != model.ClassCodeAndConfig {
		t.Fatalf("class = %s", f.Class)
	}
	if want := []string{ClassifyKeyMemory, ClassifyKeyTimeout, ClassifyKeyEnv}; !slices.Equal(f.ConfigFields, want) {
		t.Fatalf("ConfigFields = %v, want %v", f.ConfigFields, want)
	}
	if want := []string{ClassifyKeyTimeout, ClassifyKeyEnv}; !slices.Equal(f.LatestOnlyFields, want) {
		t.Fatalf("LatestOnlyFields = %v, want %v", f.LatestOnlyFields, want)
	}
	classifyWantKinds(t, classifyKinds(res, "a"), []model.StepKind{
		model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage,
	})
}

// A normal config change (published and $LATEST both still at the old value) is
// not "$LATEST changed by someone": nothing to warn about.
func TestClassifyLatestSameAsPublishedIsNotReported(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", func(c map[string]model.ManifestField) { c["memorySize"] = classifySet(512) }), classifyLatestObserved(nil))
	f := classifyFunctionOf(t, res, "a")
	if !slices.Equal(f.ConfigFields, []string{ClassifyKeyMemory}) || len(f.LatestOnlyFields) != 0 {
		t.Fatalf("fields = %v latest-only %v, want [memorySize] and none", f.ConfigFields, f.LatestOnlyFields)
	}
}

// The reported names never carry a value, whatever the field.
func TestClassifyLatestFieldNamesCarryNoValue(t *testing.T) {
	t.Parallel()
	const secret = "S3CR3T-latest-value"
	res := classifyOne(t, classifyDesired("code-2", nil), classifyLatestObserved(func(c *model.PublishedConfig) {
		c.Env["A"] = secret
		c.Env[secret] = "y"
	}))
	f := classifyFunctionOf(t, res, "a")
	for _, name := range append(slices.Clone(f.LatestOnlyFields), f.ConfigFields...) {
		if name != ClassifyKeyEnv {
			t.Fatalf("field name %q, want only %q", name, ClassifyKeyEnv)
		}
	}
}

// ConfigFields keep the fixed order when a $LATEST-only field sorts before a
// field that differs in the published version.
func TestClassifyLatestOnlyFieldKeepsTheFixedOrder(t *testing.T) {
	t.Parallel()
	o := classifyLatestObserved(func(c *model.PublishedConfig) { c.MemoryMB = 512 })
	o.Published.Env = map[string]string{"A": "other"}
	res := classifyOne(t, classifyDesired("code-1", nil), o)
	f := classifyFunctionOf(t, res, "a")
	if want := []string{ClassifyKeyMemory, ClassifyKeyEnv}; !slices.Equal(f.ConfigFields, want) {
		t.Fatalf("ConfigFields = %v, want %v", f.ConfigFields, want)
	}
	if want := []string{ClassifyKeyMemory}; !slices.Equal(f.LatestOnlyFields, want) {
		t.Fatalf("LatestOnlyFields = %v, want %v", f.LatestOnlyFields, want)
	}
}

// The architecture of $LATEST is not compared: it changes only through
// UPDATE_CODE, which rewrites $LATEST, so it never forces a code update by itself.
func TestClassifyLatestArchitectureIsNotCompared(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-2", nil), classifyLatestObserved(func(c *model.PublishedConfig) { c.Architectures = []string{"x86_64"} }))
	f := classifyFunctionOf(t, res, "a")
	if f.ArchitectureChanged || f.Class != model.ClassCodeOnly || len(f.LatestOnlyFields) != 0 || len(f.ConfigFields) != 0 {
		t.Fatalf("%+v, want a plain CODE_ONLY", f)
	}
}
