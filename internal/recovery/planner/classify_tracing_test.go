package planner

import (
	"slices"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func classifyTracing(mode string) func(map[string]model.ManifestField) {
	return func(c map[string]model.ManifestField) {
		c[ClassifyKeyTracing] = model.ManifestField{Action: model.FieldSet, Value: mode}
	}
}

func classifyObservedTracing(published, latest string) model.FunctionSnapshot {
	o := classifyLatestObserved(nil)
	o.Published.Tracing, o.Latest.Tracing = published, latest
	return o
}

// A manifest without tracing does not manage it: a function that is Active (what Serverless left) stays untouched.
func TestClassifyTracingAbsentFromTheManifestIsNotManaged(t *testing.T) {
	t.Parallel()
	for _, observed := range []string{"Active", "PassThrough"} {
		res := classifyOne(t, classifyDesired("code-1", nil), classifyObservedTracing(observed, observed))
		f := classifyFunctionOf(t, res, "a")
		if f.Class != model.ClassNoop || len(f.ConfigFields) != 0 || len(f.LatestOnlyFields) != 0 {
			t.Fatalf("observed %s: %+v, want NOOP with no fields", observed, f)
		}
		if k := classifyKinds(res, "a"); len(k) != 0 {
			t.Fatalf("observed %s: steps = %v, want none", observed, k)
		}
	}
}

func TestClassifyTracingEqualIsNoop(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"Active", "PassThrough"} {
		res := classifyOne(t, classifyDesired("code-1", classifyTracing(mode)), classifyObservedTracing(mode, mode))
		f := classifyFunctionOf(t, res, "a")
		if f.Class != model.ClassNoop || len(f.ConfigFields) != 0 || len(f.LatestOnlyFields) != 0 {
			t.Fatalf("%s: %+v, want NOOP", mode, f)
		}
	}
}

// Both directions are a config change of the published version, with or without a code change.
func TestClassifyTracingDifferenceIsAConfigChange(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ want, have string }{
		"enable":  {"Active", "PassThrough"},
		"disable": {"PassThrough", "Active"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := classifyOne(t, classifyDesired("code-1", classifyTracing(tc.want)), classifyObservedTracing(tc.have, tc.have))
			f := classifyFunctionOf(t, res, "a")
			if !slices.Equal(f.ConfigFields, []string{ClassifyKeyTracing}) {
				t.Fatalf("config fields = %v, want [tracing]", f.ConfigFields)
			}
			if len(f.LatestOnlyFields) != 0 {
				t.Fatalf("latest-only = %v, want none: the published version differs too", f.LatestOnlyFields)
			}
			res = classifyOne(t, classifyDesired("code-2", classifyTracing(tc.want)), classifyObservedTracing(tc.have, tc.have))
			f = classifyFunctionOf(t, res, "a")
			if f.Class != model.ClassCodeAndConfig || !slices.Equal(f.ConfigFields, []string{ClassifyKeyTracing}) {
				t.Fatalf("with a code change: %+v, want CODE_AND_CONFIG [tracing]", f)
			}
		})
	}
}

// Only $LATEST differs and nothing is published: reported, not applied.
func TestClassifyTracingOnlyLatestDiffersIsOnlyReported(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", classifyTracing("Active")), classifyObservedTracing("Active", "PassThrough"))
	f := classifyFunctionOf(t, res, "a")
	if f.Class != model.ClassNoop || len(f.ConfigFields) != 0 || !slices.Equal(f.LatestOnlyFields, []string{ClassifyKeyTracing}) {
		t.Fatalf("%+v, want NOOP, latest-only [tracing]", f)
	}
}
