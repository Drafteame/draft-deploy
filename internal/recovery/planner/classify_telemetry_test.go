package planner

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func classifyTrace(t *testing.T, in ClassifyInput) (*telemetrytest.Recorder, ClassifyResult, error) {
	t.Helper()
	rec, ctx := telemetrytest.NewRecorder(t)
	res, err := func() (res ClassifyResult, err error) {
		pctx, end := telemetry.Start(ctx, telemetry.SpanPlan)
		defer telemetry.EndWith(end, &err)()
		if res, err = Classify(in); err != nil {
			return res, err
		}
		telemetry.Annotate(pctx, ClassifyTraceInfo(res))
		return res, nil
	}()
	return rec, res, err
}

func TestClassifyTraceInfoOnlyCreate(t *testing.T) {
	t.Parallel()
	rec, _, err := classifyTrace(t, ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{"a": classifyDesired("c", nil), "b": classifyDesired("c", nil)}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": {Name: "svc-dev-a"}, "b": {Name: "svc-dev-b"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := rec.One(t, telemetry.SpanPlan)
	s.RequireAttr(t, "plan.functions.new", int64(2))
	for _, k := range []string{"changed_code", "changed_config", "runtime_only", "unchanged", "delete"} {
		s.RequireAttr(t, "plan.functions."+k, int64(0))
	}
}

func TestClassifyTraceInfoMixed(t *testing.T) {
	t.Parallel()
	rec, _, err := classifyTrace(t, ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{
			"new":    classifyDesired("c", nil),
			"code":   classifyDesired("code-2", nil),
			"both":   classifyDesired("code-2", func(c map[string]model.ManifestField) { c["timeout"] = classifySet(1) }),
			"config": classifyDesired("code-1", func(c map[string]model.ManifestField) { c["timeout"] = classifySet(1) }),
			"tags":   classifyDesired("code-1", func(c map[string]model.ManifestField) { c["tags"] = classifySet(map[string]string{}) }),
			"same":   classifyDesired("code-1", nil),
		}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{
			"new": {Name: "svc-dev-new"}, "code": classifyBaseObserved(), "both": classifyBaseObserved(),
			"config": classifyBaseObserved(), "tags": classifyBaseObserved(), "same": classifyBaseObserved(),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := rec.One(t, telemetry.SpanPlan)
	want := map[string]int64{"new": 1, "changed_code": 2, "changed_config": 2, "runtime_only": 1, "unchanged": 1, "delete": 0}
	for k, v := range want {
		s.RequireAttr(t, "plan.functions."+k, v)
	}
}

func TestClassifyTraceInfoWithDelete(t *testing.T) {
	t.Parallel()
	rec, res, err := classifyTrace(t, ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{"a": classifyDesired("code-1", nil)}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{
			"a": classifyBaseObserved(), "old": {Name: "svc-dev-old", Exists: true, State: "Active"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := rec.One(t, telemetry.SpanPlan)
	s.RequireAttr(t, "plan.functions.delete", int64(1))
	s.RequireAttr(t, "plan.functions.unchanged", int64(1))
	if got := ClassifyTraceInfo(res); got.Delete != 1 || got.Unchanged != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestClassifyErrorsGetAClassOnTheSpan(t *testing.T) {
	t.Parallel()
	base := func(mut func(*model.FunctionSnapshot)) ClassifyInput {
		o := classifyBaseObserved()
		if mut != nil {
			mut(&o)
		}
		return ClassifyInput{
			Manifest: classifyManifest(map[string]model.ManifestFunction{"a": classifyDesired("code-1", nil)}),
			Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": o}},
		}
	}
	cases := map[string]struct {
		in    ClassifyInput
		class string
		is    error
	}{
		"input":   {ClassifyInput{Manifest: classifyManifest(map[string]model.ManifestFunction{"a": classifyDesired("c", nil)})}, telemetry.ClassValidation, ErrClassifyInput},
		"pending": {base(func(o *model.FunctionSnapshot) { o.State = "Pending" }), telemetry.ClassConflict, ErrClassifyPending},
		"failed":  {base(func(o *model.FunctionSnapshot) { o.State = "Failed" }), telemetry.ClassUnknown, ErrClassifyFailed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec, _, err := classifyTrace(t, tc.in)
			if !errors.Is(err, tc.is) {
				t.Fatalf("err = %v", err)
			}
			rec.One(t, telemetry.SpanPlan).RequireError(t, tc.class)
		})
	}
}

func TestClassifyTelemetryNeverCarriesSecrets(t *testing.T) {
	t.Parallel()
	const secret = "S3CR3T-VALUE-xyz"
	d := classifyDesired("code-1", func(c map[string]model.ManifestField) {
		c["environment"] = classifySet(map[string]string{"TOKEN": secret, "REF": "ssm:/p/" + secret})
	})
	rec, _, err := classifyTrace(t, ClassifyInput{
		Manifest: classifyManifest(map[string]model.ManifestFunction{"a": d}),
		Snapshot: model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": classifyBaseObserved()}},
	})
	if !errors.Is(err, ErrClassifyInput) {
		t.Fatalf("err = %v", err)
	}
	telemetrytest.AssertNoValue(t, rec, secret)
}
