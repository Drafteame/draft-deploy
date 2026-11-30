package planner

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// classifyTestSHA returns a hex SHA-256 for a label.
func classifyTestSHA(label string) string {
	s := sha256.Sum256([]byte(label))
	return hex.EncodeToString(s[:])
}

func classifySet(v any) model.ManifestField {
	return model.ManifestField{Action: model.FieldSet, Value: v}
}

// classifyBaseConfig is a desired configuration that matches classifyBaseObserved.
func classifyBaseConfig() map[string]model.ManifestField {
	return map[string]model.ManifestField{
		"runtime":                classifySet("provided.al2023"),
		"handler":                classifySet("bootstrap"),
		"memorySize":             classifySet(256),
		"timeout":                classifySet(30),
		"layers":                 classifySet([]string{"arn:l:1", "arn:l:2"}),
		"environment":            classifySet(map[string]string{"A": "1", "B": "2"}),
		"snapStart":              classifySet("None"),
		"role":                   classifySet("arn:aws:iam::1:role/r"),
		"architectures":          classifySet([]string{"arm64"}),
		"vpcSubnetIds":           classifySet([]string{"s-1", "s-2"}),
		"vpcSecurityGroupIds":    classifySet([]string{"g-1", "g-2"}),
		"concurrency":            classifySet(10),
		"provisionedConcurrency": classifySet(2),
		"asyncInvoke":            classifySet(map[string]string{"maxRetryAttempts": "1"}),
		"tags":                   classifySet(map[string]string{"t": "v"}),
	}
}

func classifyBaseObserved() model.FunctionSnapshot {
	rc, pc := int32(10), int32(2)
	return model.FunctionSnapshot{
		Name: "svc-dev-a", Exists: true, AliasName: "live",
		State: "Active", LastUpdateStatus: "Successful",
		PublishedCodeSHA256: base64Of(classifyTestSHA("code-1")),
		Published: model.PublishedConfig{
			Runtime: "provided.al2023", Handler: "bootstrap", MemoryMB: 256, TimeoutSec: 30,
			Layers: []string{"arn:l:1", "arn:l:2"}, Env: map[string]string{"A": "1", "B": "2"},
			SnapStart: "None", Role: "arn:aws:iam::1:role/r", Architectures: []string{"arm64"},
			VPCSubnetIDs: []string{"s-1", "s-2"}, VPCSecurityGroupIDs: []string{"g-1", "g-2"},
		},
		ReservedConcurrency: &rc, ProvisionedConcurrency: &pc,
		AsyncInvoke: map[string]string{"maxRetryAttempts": "1"},
		Tags:        map[string]string{"t": "v", "aws:cloudformation:stack-name": "x"},
	}
}

func base64Of(hexSum string) string {
	b, _ := hex.DecodeString(hexSum)
	return base64.StdEncoding.EncodeToString(b)
}

func classifyDesired(code string, mut func(map[string]model.ManifestField)) model.ManifestFunction {
	cfg := classifyBaseConfig()
	if mut != nil {
		mut(cfg)
	}
	return model.ManifestFunction{Name: "svc-dev-a", ZipSHA256: classifyTestSHA(code), Config: cfg}
}

// classifyOne classifies a single function "a".
func classifyManifest(fns map[string]model.ManifestFunction) model.Manifest {
	return model.Manifest{Service: "svc", Stage: "dev", Functions: fns}
}

func classifyWantFields(t *testing.T, res ClassifyResult, fn string, want []string) {
	t.Helper()
	var got []string
	for _, s := range res.Steps {
		if s.Function == fn && s.Kind == model.StepUpdateUnpublishedField {
			got = append(got, s.Field)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("fields = %v, want %v", got, want)
	}
}

func classifyOne(t *testing.T, d model.ManifestFunction, o model.FunctionSnapshot) ClassifyResult {
	t.Helper()
	res, err := Classify(ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{"a": d}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": o}},
	})
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	return res
}

func classifyKinds(res ClassifyResult, fn string) []model.StepKind {
	var out []model.StepKind
	for _, s := range res.Steps {
		if s.Function == fn {
			out = append(out, s.Kind)
		}
	}
	return out
}

func classifyClass(t *testing.T, res ClassifyResult, key string) model.Classification {
	t.Helper()
	for _, f := range res.Functions {
		if f.Key == key {
			return f.Class
		}
	}
	t.Fatalf("function %q not classified", key)
	return ""
}

func classifyWantKinds(t *testing.T, got, want []model.StepKind) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
}

func TestClassifyNewFunction(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", nil), model.FunctionSnapshot{Name: "svc-dev-a"})
	if c := classifyClass(t, res, "a"); c != model.ClassCreate {
		t.Fatalf("class = %s", c)
	}
	classifyWantKinds(t, classifyKinds(res, "a"), []model.StepKind{
		model.StepCreateFunction,
		model.StepUpdateUnpublishedField, model.StepUpdateUnpublishedField, // reserved, tags: need only the function
		model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias,
		model.StepUpdateUnpublishedField, model.StepUpdateUnpublishedField, // provisioned, async: need the alias
	})
	classifyWantFields(t, res, "a", []string{ClassifyFieldReserved, ClassifyFieldTags, ClassifyFieldProvisioned, ClassifyFieldAsync})
	// Exact order, field by field: nothing on the alias before UPDATE_ALIAS.
	var seq []string
	for _, s := range res.Steps {
		seq = append(seq, string(s.Kind)+":"+s.Field)
	}
	want := []string{
		"ENSURE_IAM:", "CREATE_FUNCTION:", "UPDATE_UNPUBLISHED_FIELD:reservedConcurrency", "UPDATE_UNPUBLISHED_FIELD:tags",
		"PUBLISH_VERSION:", "PREFLIGHT:", "UPDATE_ALIAS:",
		"UPDATE_UNPUBLISHED_FIELD:provisionedConcurrency", "UPDATE_UNPUBLISHED_FIELD:asyncInvoke",
		"RECONCILE_HTTP_API:", "SYNC_TRIGGERS:", "VALIDATE_SERVICE:",
	}
	if !slices.Equal(seq, want) {
		t.Fatalf("seq = %v\nwant %v", seq, want)
	}
}

func TestClassifyExistingFunctionKeepsAsyncBeforeTheVersion(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-2", func(c map[string]model.ManifestField) {
		c["asyncInvoke"] = classifySet(map[string]string{"maxRetryAttempts": "0"})
		c["tags"] = classifySet(map[string]string{"t": "n"})
		c["concurrency"] = classifySet(11)
		c["provisionedConcurrency"] = classifySet(7)
	}), classifyBaseObserved())
	var seq []string
	for _, s := range res.Steps {
		if s.Function == "a" {
			seq = append(seq, string(s.Kind)+":"+s.Field)
		}
	}
	want := []string{
		"UPDATE_CODE:", "UPDATE_UNPUBLISHED_FIELD:reservedConcurrency", "UPDATE_UNPUBLISHED_FIELD:asyncInvoke", "UPDATE_UNPUBLISHED_FIELD:tags",
		"PUBLISH_VERSION:", "PREFLIGHT:", "UPDATE_ALIAS:", "UPDATE_UNPUBLISHED_FIELD:provisionedConcurrency", "VALIDATE_STAGE:",
	}
	if !slices.Equal(seq, want) {
		t.Fatalf("seq = %v\nwant %v", seq, want)
	}
}

func TestClassifyCodeChange(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-2", nil), classifyBaseObserved())
	if c := classifyClass(t, res, "a"); c != model.ClassCodeOnly {
		t.Fatalf("class = %s", c)
	}
	classifyWantKinds(t, classifyKinds(res, "a"), []model.StepKind{
		model.StepUpdateCode, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage,
	})
}

func TestClassifyPublishedConfigFieldsEachChangeConfig(t *testing.T) {
	t.Parallel()
	cases := map[string]func(map[string]model.ManifestField){
		"runtime":      func(c map[string]model.ManifestField) { c["runtime"] = classifySet("go1.x") },
		"handler":      func(c map[string]model.ManifestField) { c["handler"] = classifySet("main") },
		"memory":       func(c map[string]model.ManifestField) { c["memorySize"] = classifySet(512) },
		"timeout":      func(c map[string]model.ManifestField) { c["timeout"] = classifySet(60) },
		"layers order": func(c map[string]model.ManifestField) { c["layers"] = classifySet([]string{"arn:l:2", "arn:l:1"}) },
		"layers add": func(c map[string]model.ManifestField) {
			c["layers"] = classifySet([]string{"arn:l:1", "arn:l:2", "arn:l:3"})
		},
		"env value": func(c map[string]model.ManifestField) {
			c["environment"] = classifySet(map[string]string{"A": "9", "B": "2"})
		},
		"env key":     func(c map[string]model.ManifestField) { c["environment"] = classifySet(map[string]string{"A": "1"}) },
		"snapstart":   func(c map[string]model.ManifestField) { c["snapStart"] = classifySet("PublishedVersions") },
		"role":        func(c map[string]model.ManifestField) { c["role"] = classifySet("arn:aws:iam::1:role/other") },
		"vpc subnets": func(c map[string]model.ManifestField) { c["vpcSubnetIds"] = classifySet([]string{"s-1", "s-3"}) },
		"vpc sgs":     func(c map[string]model.ManifestField) { c["vpcSecurityGroupIds"] = classifySet([]string{"g-1"}) },
		"env removed": func(c map[string]model.ManifestField) {
			c["environment"] = model.ManifestField{Action: model.FieldRemove}
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := classifyOne(t, classifyDesired("code-1", mut), classifyBaseObserved())
			if c := classifyClass(t, res, "a"); c != model.ClassConfigOnly {
				t.Fatalf("class = %s", c)
			}
			classifyWantKinds(t, classifyKinds(res, "a"), []model.StepKind{
				model.StepUpdatePublishedConfig, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage,
			})
		})
	}
}

func TestClassifyEquivalentConfigIsNoop(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		mut func(map[string]model.ManifestField)
		obs func(*model.FunctionSnapshot)
	}{
		"snapstart empty vs None":       {mut: func(c map[string]model.ManifestField) { c["snapStart"] = classifySet("") }},
		"snapstart None vs empty":       {obs: func(o *model.FunctionSnapshot) { o.Published.SnapStart = "" }},
		"subnets other order":           {mut: func(c map[string]model.ManifestField) { c["vpcSubnetIds"] = classifySet([]string{"s-2", "s-1"}) }},
		"sgs other order":               {mut: func(c map[string]model.ManifestField) { c["vpcSecurityGroupIds"] = classifySet([]string{"g-2", "g-1"}) }},
		"tags as map, aws tags ignored": {mut: func(c map[string]model.ManifestField) { c["tags"] = classifySet(map[string]any{"t": "v"}) }},
		"default architecture is arm64": {
			mut: func(c map[string]model.ManifestField) { c["architectures"] = classifySet([]string{}) },
		},
		"architecture empty, no architectures": {
			mut: func(c map[string]model.ManifestField) {
				delete(c, "architectures")
				c["architecture"] = classifySet("")
			},
		},
		"logRetentionDays is ignored": {
			mut: func(c map[string]model.ManifestField) { c["logRetentionDays"] = classifySet(999) },
		},
		"events and alias are ignored": {
			mut: func(c map[string]model.ManifestField) {
				c["events"] = classifySet([]any{map[string]any{"x": 1}})
				c["alias"] = classifySet("other")
			},
		},
		"env nil vs empty": {
			mut: func(c map[string]model.ManifestField) { c["environment"] = classifySet(map[string]string{}) },
			obs: func(o *model.FunctionSnapshot) { o.Published.Env = nil },
		},
		"role name vs arn": {mut: func(c map[string]model.ManifestField) { c["role"] = classifySet("r") }},
		"preserved field": {mut: func(c map[string]model.ManifestField) {
			c["memorySize"] = model.ManifestField{Action: model.FieldPreserve}
		}},
		"absent fields": {mut: func(c map[string]model.ManifestField) { delete(c, "handler"); delete(c, "tags") }},
		"json numbers":  {mut: func(c map[string]model.ManifestField) { c["memorySize"] = classifySet(float64(256)) }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := classifyBaseObserved()
			if tc.obs != nil {
				tc.obs(&o)
			}
			res := classifyOne(t, classifyDesired("code-1", tc.mut), o)
			if c := classifyClass(t, res, "a"); c != model.ClassNoop {
				t.Fatalf("class = %s (%+v)", c, res.Functions)
			}
			if k := classifyKinds(res, "a"); len(k) != 0 {
				t.Fatalf("steps = %v, want none", k)
			}
		})
	}
}

func TestClassifyOutOfVersionOnly(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		mut   func(map[string]model.ManifestField)
		field string
	}{
		"reserved": {func(c map[string]model.ManifestField) { c["concurrency"] = classifySet(20) }, "reservedConcurrency"},
		"reserved removed": {func(c map[string]model.ManifestField) {
			c["concurrency"] = model.ManifestField{Action: model.FieldRemove}
		}, "reservedConcurrency"},
		"provisioned": {func(c map[string]model.ManifestField) { c["provisionedConcurrency"] = classifySet(5) }, "provisionedConcurrency"},
		"async": {func(c map[string]model.ManifestField) {
			c["asyncInvoke"] = classifySet(map[string]string{"maxRetryAttempts": "2"})
		}, "asyncInvoke"},
		"destinations": {func(c map[string]model.ManifestField) {
			c["asyncInvoke"] = model.ManifestField{Action: model.FieldPreserve}
			c["destinations"] = classifySet(map[string]string{"onFailure": "arn:q"})
		}, "asyncInvoke"},
		"tags": {func(c map[string]model.ManifestField) { c["tags"] = classifySet(map[string]string{"t": "other"}) }, "tags"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := classifyOne(t, classifyDesired("code-1", tc.mut), classifyBaseObserved())
			f := res.Functions[0]
			if f.Class != model.ClassConfigOnly || !f.OutOfVersionOnly {
				t.Fatalf("class = %s outOfVersionOnly=%v", f.Class, f.OutOfVersionOnly)
			}
			want := []model.StepKind{model.StepUpdateUnpublishedField}
			if tc.field == ClassifyFieldProvisioned {
				// Only the provisioned change is validated: the check waits for it to be ready.
				want = append(want, model.StepValidateStage)
			}
			classifyWantKinds(t, classifyKinds(res, "a"), want)
			for _, s := range res.Steps {
				if s.Function == "a" && s.Kind == model.StepUpdateUnpublishedField && s.Field != tc.field {
					t.Fatalf("field = %q, want %q", s.Field, tc.field)
				}
			}
		})
	}
}

func TestClassifyCodeAndConfigNeedsOneVersion(t *testing.T) {
	t.Parallel()
	d := classifyDesired("code-2", func(c map[string]model.ManifestField) {
		c["memorySize"] = classifySet(512)
		c["tags"] = classifySet(map[string]string{"t": "new"})
	})
	res := classifyOne(t, d, classifyBaseObserved())
	if c := classifyClass(t, res, "a"); c != model.ClassCodeAndConfig {
		t.Fatalf("class = %s", c)
	}
	classifyWantKinds(t, classifyKinds(res, "a"), []model.StepKind{
		model.StepUpdateCode, model.StepUpdatePublishedConfig, model.StepUpdateUnpublishedField,
		model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage,
	})
	n := 0
	for _, k := range classifyKinds(res, "a") {
		if k == model.StepPublishVersion {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("PUBLISH_VERSION steps = %d, want 1", n)
	}
}

func TestClassifyNoChange(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", nil), classifyBaseObserved())
	if c := classifyClass(t, res, "a"); c != model.ClassNoop {
		t.Fatalf("class = %s", c)
	}
	for _, s := range res.Steps {
		if s.Function != "" {
			t.Fatalf("unexpected function step %+v", s)
		}
	}
}

func TestClassifyDelete(t *testing.T) {
	t.Parallel()
	res, err := Classify(ClassifyInput{
		Manifest: classifyManifest(nil),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"old": {Name: "svc-dev-old", Exists: true, State: "Active", LastUpdateStatus: "Successful"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if c := classifyClass(t, res, "old"); c != model.ClassDelete {
		t.Fatalf("class = %s", c)
	}
	classifyWantKinds(t, classifyKinds(res, "old"), []model.StepKind{model.StepDeleteFunction})
}

func TestClassifyAbsentAndNotDesiredIsNotDeleted(t *testing.T) {
	t.Parallel()
	res, err := Classify(ClassifyInput{
		Manifest: classifyManifest(nil),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"gone": {Name: "svc-dev-gone"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Functions) != 0 {
		t.Fatalf("functions = %+v, want none", res.Functions)
	}
	for _, s := range res.Steps {
		if s.Kind == model.StepDeleteFunction {
			t.Fatal("deleting a function that does not exist")
		}
	}
}

func TestClassifyMixedPlanOrder(t *testing.T) {
	t.Parallel()
	res, err := Classify(ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{
			"a": classifyDesired("code-1", func(c map[string]model.ManifestField) { c["tags"] = classifySet(map[string]string{"t": "x"}) }),
			"b": classifyDesired("code-2", nil),
			"n": classifyDesired("code-1", nil),
			"z": classifyDesired("code-9", nil),
		}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{
			"a":     classifyBaseObserved(),
			"b":     classifyBaseObserved(),
			"n":     classifyBaseObserved(),
			"z":     {Name: "svc-dev-a"},
			"old":   {Name: "svc-dev-old", Exists: true, State: "Active", LastUpdateStatus: "Successful"},
			"ghost": {Name: "svc-dev-ghost"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, s := range res.Steps {
		seq = append(seq, string(s.Kind)+":"+s.Function)
	}
	first := func(kind model.StepKind, fn string) int {
		for i, s := range res.Steps {
			if s.Kind == kind && s.Function == fn {
				return i
			}
		}
		t.Fatalf("missing %s %s in %v", kind, fn, seq)
		return -1
	}
	if res.Steps[0].Kind != model.StepEnsureIAM {
		t.Fatalf("first step = %v, want ENSURE_IAM", res.Steps[0].Kind)
	}
	if res.Steps[len(res.Steps)-1].Kind != model.StepDeleteFunction {
		t.Fatalf("last step = %v, want DELETE_FUNCTION: %v", res.Steps[len(res.Steps)-1].Kind, seq)
	}
	if first(model.StepCreateFunction, "z") > first(model.StepUpdateCode, "b") || first(model.StepCreateFunction, "z") > first(model.StepUpdateUnpublishedField, "a") {
		t.Fatalf("create must precede every update: %v", seq)
	}
	for _, g := range []model.StepKind{model.StepReconcileHTTPAPI, model.StepSyncTriggers} {
		if first(g, "") < first(model.StepUpdateAlias, "b") || first(g, "") > first(model.StepValidateService, "") {
			t.Fatalf("%s misplaced: %v", g, seq)
		}
	}
	if first(model.StepValidateService, "") > first(model.StepDeleteFunction, "old") {
		t.Fatalf("delete must come after VALIDATE_SERVICE: %v", seq)
	}
	for _, s := range res.Steps[first(model.StepValidateService, ""):] {
		if s.Kind != model.StepValidateService && s.Kind != model.StepDeleteFunction {
			t.Fatalf("only deletes may follow validation: %v", seq)
		}
	}
	if classifyClass(t, res, "n") != model.ClassNoop || len(classifyKinds(res, "n")) != 0 {
		t.Fatalf("noop function must have no steps: %v", seq)
	}
	for i, s := range res.Steps {
		if s.Number != int64(i+1) {
			t.Fatalf("step %d numbered %d", i, s.Number)
		}
	}
}

func TestClassifyUnstableObservation(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		mut       func(*model.FunctionSnapshot)
		retryable bool
	}{
		"update in progress": {func(o *model.FunctionSnapshot) { o.LastUpdateStatus = "InProgress" }, true},
		"state pending":      {func(o *model.FunctionSnapshot) { o.State = "Pending" }, true},
		"update failed":      {func(o *model.FunctionSnapshot) { o.LastUpdateStatus = "Failed" }, false},
		"state failed":       {func(o *model.FunctionSnapshot) { o.State = "Failed" }, false},
		"state empty":        {func(o *model.FunctionSnapshot) { o.State = "" }, false},
		"state unknown":      {func(o *model.FunctionSnapshot) { o.State = "Deactivating" }, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := classifyBaseObserved()
			tc.mut(&o)
			_, err := Classify(ClassifyInput{
				Manifest: classifyManifest(map[string]model.ManifestFunction{"a": classifyDesired("code-1", nil)}),
				Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": o}},
			})
			if !errors.Is(err, ErrClassifyUnstable) {
				t.Fatalf("err = %v, want ErrClassifyUnstable", err)
			}
			if errors.Is(err, ErrClassifyPending) != tc.retryable || errors.Is(err, ErrClassifyFailed) == tc.retryable {
				t.Fatalf("pending=%v failed=%v, want retryable=%v", errors.Is(err, ErrClassifyPending), errors.Is(err, ErrClassifyFailed), tc.retryable)
			}
			var ue *ClassifyUnstableError
			if !errors.As(err, &ue) || len(ue.Functions) != 1 || ue.Functions[0].Key != "a" || ue.Retryable() != tc.retryable {
				t.Fatalf("typed error = %+v", ue)
			}
		})
	}
}

func TestClassifyPendingAndFailedTogetherIsNotRetryable(t *testing.T) {
	t.Parallel()
	p, f := classifyBaseObserved(), classifyBaseObserved()
	p.State, f.LastUpdateStatus = "Pending", "Failed"
	_, err := Classify(ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{"a": classifyDesired("code-1", nil), "b": classifyDesired("code-1", nil)}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": p, "b": f}},
	})
	var ue *ClassifyUnstableError
	if !errors.As(err, &ue) || len(ue.Functions) != 2 || ue.Retryable() || !errors.Is(err, ErrClassifyFailed) {
		t.Fatalf("err = %v", err)
	}
}

func TestClassifyInactiveIsStable(t *testing.T) {
	t.Parallel()
	o := classifyBaseObserved()
	o.State = "Inactive"
	res := classifyOne(t, classifyDesired("code-2", nil), o)
	if c := classifyClass(t, res, "a"); c != model.ClassCodeOnly {
		t.Fatalf("class = %s", c)
	}
}

func TestClassifyDeleteCandidateNeedsNoStability(t *testing.T) {
	t.Parallel()
	for _, o := range []model.FunctionSnapshot{
		{Name: "svc-dev-old", Exists: true, State: "Pending"},
		{Name: "svc-dev-old", Exists: true, State: "Failed", LastUpdateStatus: "Failed"},
	} {
		res, err := Classify(ClassifyInput{
			Manifest: classifyManifest(nil),
			Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"old": o}},
		})
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if classifyClass(t, res, "old") != model.ClassDelete {
			t.Fatalf("not deleted: %+v", res.Functions)
		}
	}
}

func TestClassifyRefusesToDeleteForeignFunctions(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		m    model.Manifest
		name string
	}{
		"other service": {classifyManifest(nil), "other-dev-fn"},
		"no service":    {model.Manifest{}, "svc-dev-old"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := Classify(ClassifyInput{
				Manifest: tc.m,
				Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"x": {Name: tc.name, Exists: true, State: "Active"}}},
			})
			if !errors.Is(err, ErrClassifyInput) || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestClassifyDeterministicWhateverTheInputOrder(t *testing.T) {
	t.Parallel()
	build := func(keys []string) ClassifyResult {
		m := map[string]model.ManifestFunction{}
		s := map[string]model.FunctionSnapshot{}
		for _, k := range keys {
			m[k] = classifyDesired("code-2", nil)
			s[k] = classifyBaseObserved()
		}
		s["old2"] = model.FunctionSnapshot{Name: "svc-dev-o2", Exists: true, State: "Active"}
		s["old1"] = model.FunctionSnapshot{Name: "svc-dev-o1", Exists: true, State: "Active"}
		res, err := Classify(ClassifyInput{Manifest: classifyManifest(m), Snapshot: model.Snapshot{Functions: s}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	a := build([]string{"c", "a", "b"})
	for range 20 {
		b := build([]string{"b", "c", "a"})
		if !slices.EqualFunc(a.Steps, b.Steps, func(x, y ClassifyStep) bool { return x == y }) {
			t.Fatalf("plans differ:\n%v\n%v", a.Steps, b.Steps)
		}
	}
	if a.Steps[1].Function != "a" {
		t.Fatalf("not sorted by key: %+v", a.Steps[:3])
	}
}

func TestClassifyStepNumbersAreConsecutiveFromOne(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-2", nil), classifyBaseObserved())
	if len(res.Steps) == 0 || res.Steps[0].Number != 1 {
		t.Fatalf("steps = %+v", res.Steps)
	}
	for i, s := range res.Steps {
		if s.Number != int64(i+1) {
			t.Fatalf("step %d has number %d", i, s.Number)
		}
	}
}

func TestClassifyGlobalStepsAlwaysPresent(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", nil), classifyBaseObserved())
	var got []model.StepKind
	for _, s := range res.Steps {
		got = append(got, s.Kind)
	}
	classifyWantKinds(t, got, []model.StepKind{
		model.StepEnsureIAM, model.StepReconcileHTTPAPI, model.StepSyncTriggers, model.StepValidateService,
	})
}

func TestClassifyCodeComparesHexAndBase64(t *testing.T) {
	t.Parallel()
	o := classifyBaseObserved()
	o.PublishedCodeSHA256 = classifyTestSHA("code-1") // hex form
	res := classifyOne(t, classifyDesired("code-1", nil), o)
	if c := classifyClass(t, res, "a"); c != model.ClassNoop {
		t.Fatalf("hex observed: class = %s", c)
	}
	d := classifyDesired("code-1", nil)
	d.ZipSHA256 = base64Of(d.ZipSHA256)
	res = classifyOne(t, d, classifyBaseObserved())
	if c := classifyClass(t, res, "a"); c != model.ClassNoop {
		t.Fatalf("base64 desired: class = %s", c)
	}
}

func TestClassifyMissingPublishedCodeHashCountsAsCodeChange(t *testing.T) {
	t.Parallel()
	o := classifyBaseObserved()
	o.PublishedCodeSHA256 = ""
	res := classifyOne(t, classifyDesired("code-1", nil), o)
	if c := classifyClass(t, res, "a"); c != model.ClassCodeOnly {
		t.Fatalf("class = %s", c)
	}
}

func TestClassifyRejectsBadInput(t *testing.T) {
	t.Parallel()
	_, err := Classify(ClassifyInput{Manifest: model.Manifest{Functions: map[string]model.ManifestFunction{"a": classifyDesired("c", nil)}}})
	if !errors.Is(err, ErrClassifyInput) {
		t.Fatalf("not observed: err = %v", err)
	}
	d := classifyDesired("c", func(c map[string]model.ManifestField) {
		c["environment"] = model.ManifestField{Action: model.FieldSet, Ref: "ssm:/x:3"}
	})
	_, err = Classify(ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{"a": d}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": classifyBaseObserved()}},
	})
	if !errors.Is(err, ErrClassifyInput) {
		t.Fatalf("unresolved ref: err = %v", err)
	}
}

func TestClassifyArchitectureChangeIsACodeChange(t *testing.T) {
	t.Parallel()
	// Same zip, other architecture: Lambda changes it only with UpdateFunctionCode.
	res := classifyOne(t, classifyDesired("code-1", func(c map[string]model.ManifestField) {
		c["architectures"] = classifySet([]string{"x86_64"})
	}), classifyBaseObserved())
	f := res.Functions[0]
	if f.Class != model.ClassCodeOnly || !f.CodeChanged || !f.ArchitectureChanged || len(f.ConfigFields) != 0 {
		t.Fatalf("%+v", f)
	}
	classifyWantKinds(t, classifyKinds(res, "a"), []model.StepKind{
		model.StepUpdateCode, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage,
	})
	// Plus another published field: CODE_AND_CONFIG, still one version.
	res = classifyOne(t, classifyDesired("code-1", func(c map[string]model.ManifestField) {
		c["architectures"] = classifySet([]string{"x86_64"})
		c["timeout"] = classifySet(5)
	}), classifyBaseObserved())
	if c := classifyClass(t, res, "a"); c != model.ClassCodeAndConfig {
		t.Fatalf("class = %s", c)
	}
}

func TestClassifyArchitectureFallbackKey(t *testing.T) {
	t.Parallel()
	for arch, wantChange := range map[string]bool{"": false, "arm64": false, "x86_64": true, "whatever": false} {
		res := classifyOne(t, classifyDesired("code-1", func(c map[string]model.ManifestField) {
			delete(c, "architectures")
			c["architecture"] = classifySet(arch)
		}), classifyBaseObserved())
		if got := res.Functions[0].ArchitectureChanged; got != wantChange {
			t.Fatalf("architecture %q: changed = %v, want %v", arch, got, wantChange)
		}
	}
}

func TestClassifyRemoveOfConcurrency(t *testing.T) {
	t.Parallel()
	remove := model.ManifestField{Action: model.FieldRemove}
	cases := map[string]struct {
		key, field string
		observed   func(*model.FunctionSnapshot)
		change     bool
	}{
		"reserved with value":       {"concurrency", ClassifyFieldReserved, func(*model.FunctionSnapshot) {}, true},
		"reserved without value":    {"concurrency", ClassifyFieldReserved, func(o *model.FunctionSnapshot) { o.ReservedConcurrency = nil }, false},
		"provisioned with value":    {"provisionedConcurrency", ClassifyFieldProvisioned, func(*model.FunctionSnapshot) {}, true},
		"provisioned without value": {"provisionedConcurrency", ClassifyFieldProvisioned, func(o *model.FunctionSnapshot) { o.ProvisionedConcurrency = nil }, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := classifyBaseObserved()
			tc.observed(&o)
			res := classifyOne(t, classifyDesired("code-1", func(c map[string]model.ManifestField) { c[tc.key] = remove }), o)
			if !tc.change {
				if c := classifyClass(t, res, "a"); c != model.ClassNoop {
					t.Fatalf("class = %s", c)
				}
				return
			}
			f := res.Functions[0]
			if f.Class != model.ClassConfigOnly || !f.OutOfVersionOnly {
				t.Fatalf("%+v", f)
			}
			classifyWantFields(t, res, "a", []string{tc.field})
		})
	}
}

func TestClassifyAbsentKeysArePreserved(t *testing.T) {
	t.Parallel()
	// main never removes layers, VPC or destinations: absent means untouched,
	// even if AWS has them.
	for _, key := range []string{"layers", "vpcSubnetIds", "vpcSecurityGroupIds", "destinations", "concurrency", "provisionedConcurrency", "tags"} {
		o := classifyBaseObserved()
		o.AsyncInvoke = map[string]string{"onFailure": "arn:q"}
		res := classifyOne(t, classifyDesired("code-1", func(c map[string]model.ManifestField) {
			delete(c, key)
			delete(c, "asyncInvoke")
		}), o)
		if c := classifyClass(t, res, "a"); c != model.ClassNoop {
			t.Fatalf("absent %s: class = %s", key, c)
		}
	}
}

func TestClassifyTags(t *testing.T) {
	t.Parallel()
	cases := map[string]map[string]string{
		"added":        {"t": "v", "n": "1"},
		"removed":      {},
		"changed":      {"t": "other"},
		"empty set":    nil,
		"replaced key": {"x": "v"},
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := classifyOne(t, classifyDesired("code-1", func(c map[string]model.ManifestField) { c["tags"] = classifySet(want) }), classifyBaseObserved())
			f := res.Functions[0]
			if f.Class != model.ClassConfigOnly || !f.OutOfVersionOnly {
				t.Fatalf("%+v", f)
			}
			classifyWantFields(t, res, "a", []string{ClassifyFieldTags})
		})
	}
	t.Run("aws tags only observed, empty desired", func(t *testing.T) {
		t.Parallel()
		o := classifyBaseObserved()
		o.Tags = map[string]string{"aws:x": "y"}
		res := classifyOne(t, classifyDesired("code-1", func(c map[string]model.ManifestField) { c["tags"] = classifySet(map[string]string{}) }), o)
		if c := classifyClass(t, res, "a"); c != model.ClassNoop {
			t.Fatalf("class = %s", c)
		}
	})
}

// classifyPrepareKeys is the list of keys written by manifestConfig in prepare
// (P1, internal/actions/prepare/prepare.go), with what Classify does with each:
// "compared" changes the plan, "ignored" never does. If P1 adds, renames or
// removes a key this table must be updated with it; a key that P1 emits and
// is not here is a silent gap (that is the point of this test).
var classifyPrepareKeys = []struct {
	key    string
	policy string
	value  any // a value that differs from classifyBaseObserved
}{
	{"alias", "ignored", "other"},
	{"architecture", "ignored", "x86_64"}, // fallback: only read when architectures is absent
	{"architectures", "compared", []string{"x86_64"}},
	{"runtime", "compared", "go1.x"},
	{"role", "compared", "arn:aws:iam::1:role/other"},
	{"timeout", "compared", 1},
	{"memorySize", "compared", 1},
	{"logRetentionDays", "ignored", 1}, // not drift: it lives in the log group; run applies it after the deploy
	{"environment", "compared", map[string]string{"Z": "1"}},
	{"layers", "compared", []string{"arn:other"}},
	{"vpcSubnetIds", "compared", []string{"s-9"}},
	{"vpcSecurityGroupIds", "compared", []string{"g-9"}},
	{"concurrency", "compared", 99},
	{"provisionedConcurrency", "compared", 99},
	{"destinations", "compared", map[string]string{"onFailure": "arn:other"}},
	{"tags", "compared", map[string]string{"z": "1"}},
	{"events", "ignored", []any{"x"}},
}

func TestClassifyPolicyForKeysPrepareEmits(t *testing.T) {
	t.Parallel()
	for _, k := range classifyPrepareKeys {
		t.Run(k.key, func(t *testing.T) {
			t.Parallel()
			res := classifyOne(t, classifyDesired("code-1", func(c map[string]model.ManifestField) {
				c[k.key] = classifySet(k.value)
				if k.key == "architecture" {
					c["architectures"] = classifySet([]string{"arm64"})
				}
			}), classifyBaseObserved())
			changed := res.Functions[0].Class != model.ClassNoop
			if changed != (k.policy == "compared") {
				t.Fatalf("key %s policy %s but class = %s", k.key, k.policy, res.Functions[0].Class)
			}
		})
	}
}

func TestClassifyUnresolvedSSMInEnvironment(t *testing.T) {
	t.Parallel()
	d := classifyDesired("code-1", func(c map[string]model.ManifestField) {
		c["environment"] = classifySet(map[string]string{"DB_PASS": "ssm:/secret/value", "OK": "1"})
	})
	_, err := Classify(ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{"a": d}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": classifyBaseObserved()}},
	})
	if !errors.Is(err, ErrClassifyInput) || !strings.Contains(err.Error(), "DB_PASS") || strings.Contains(err.Error(), "secret/value") {
		t.Fatalf("err = %v", err)
	}
}

func TestClassifyNeverReturnsDriftOrUnsupported(t *testing.T) {
	t.Parallel()
	// DRIFT is computed by L3; UNSUPPORTED_CHANGE is reserved (none defined yet).
	res, err := Classify(ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{
			"a": classifyDesired("code-2", func(c map[string]model.ManifestField) { c["timeout"] = classifySet(1) }),
			"b": classifyDesired("code-1", nil),
			"c": classifyDesired("code-1", nil),
		}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{
			"a": classifyBaseObserved(), "b": classifyBaseObserved(), "c": {Name: "svc-dev-c"},
			"d": {Name: "svc-dev-d", Exists: true, State: "Active"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Functions {
		if f.Class == model.ClassDrift || f.Class == model.ClassUnsupportedChange {
			t.Fatalf("%s classified %s", f.Key, f.Class)
		}
	}
}

func TestClassifyProvisionedOrderWithNewVersion(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-2", func(c map[string]model.ManifestField) {
		c["provisionedConcurrency"] = classifySet(7)
		c["concurrency"] = classifySet(11)
	}), classifyBaseObserved())
	var seq []string
	for _, s := range res.Steps {
		if s.Function == "a" {
			seq = append(seq, string(s.Kind)+":"+s.Field)
		}
	}
	want := []string{
		"UPDATE_CODE:", "UPDATE_UNPUBLISHED_FIELD:reservedConcurrency", "PUBLISH_VERSION:", "PREFLIGHT:",
		"UPDATE_ALIAS:", "UPDATE_UNPUBLISHED_FIELD:provisionedConcurrency", "VALIDATE_STAGE:",
	}
	if !slices.Equal(seq, want) {
		t.Fatalf("seq = %v\nwant %v", seq, want)
	}
}
