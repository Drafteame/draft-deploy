package planner

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const traceSentinel = "SENTINEL-DRIFT-VALUE-5e8a41d0"

func TestTraceInfoCountsEveryClass(t *testing.T) {
	t.Parallel()
	res := ClassifyResult{Functions: []ClassifyFunction{
		{Key: "a", Class: model.ClassCreate},
		{Key: "b", Class: model.ClassCodeOnly},
		{Key: "c", Class: model.ClassCodeAndConfig},
		{Key: "d", Class: model.ClassConfigOnly},
		{Key: "e", Class: model.ClassConfigOnly, OutOfVersionOnly: true},
		{Key: "f", Class: model.ClassNoop},
		{Key: "g", Class: model.ClassNoop},
		{Key: "h", Class: model.ClassDelete},
	}}
	want := telemetry.PlanInfo{New: 1, ChangedCode: 2, ChangedConfig: 2, RuntimeOnly: 1, Unchanged: 2, Delete: 1}
	got := TraceInfo(res)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestTraceInfoOfEmptyResultIsZero(t *testing.T) {
	t.Parallel()
	if got := TraceInfo(ClassifyResult{}); fmt.Sprint(got) != fmt.Sprint(telemetry.PlanInfo{}) {
		t.Fatalf("got %+v", got)
	}
}

func TestTraceInfoOfRealClassify(t *testing.T) {
	t.Parallel()
	m := classifyManifest(map[string]model.ManifestFunction{
		"new":  classifyDesired("code-1", nil),
		"same": classifyDesired("code-1", nil),
	})
	snap := model.Snapshot{Functions: map[string]model.FunctionSnapshot{
		"same": classifyBaseObserved(),
		"new":  {Name: "svc-dev-new"},
	}}
	res, err := Classify(ClassifyInput{Manifest: m, Snapshot: snap})
	if err != nil {
		t.Fatal(err)
	}
	got := TraceInfo(res)
	if got.New != 1 || got.Unchanged != 1 || got.ChangedCode+got.ChangedConfig+got.Delete+got.RuntimeOnly != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestDriftTraceInfoListsFunctionsWithoutValues(t *testing.T) {
	t.Parallel()
	rep := DriftReport{Status: DriftStatusDrift, Drifts: []Drift{
		{Function: "b", Field: "memorySize", Baseline: "128", Observed: "256"},
		{Function: "a", Field: "env", Baseline: traceSentinel, Observed: traceSentinel, Sensitive: true},
		{Function: "a", Field: "timeout", Baseline: "3", Observed: "4"},
	}}
	got := DriftTraceInfo(rep)
	if !got.DriftDetected || fmt.Sprint(got.DriftFunctions) != "[a b]" {
		t.Fatalf("got %+v", got)
	}

	rec, ctx := telemetrytest.NewRecorder(t)
	_, end := telemetry.Start(ctx, telemetry.SpanPlan, got) // what G1 does
	end(nil)
	sp := rec.One(t, telemetry.SpanPlan)
	sp.RequireAttr(t, "plan.drift.detected", true)
	sp.RequireAttr(t, "plan.drift.functions", "a,b")
	telemetrytest.AssertNoValue(t, rec, traceSentinel, "memorySize")
}

func TestDriftTraceInfoCleanReport(t *testing.T) {
	t.Parallel()
	got := DriftTraceInfo(DriftReport{Status: DriftStatusClean})
	if got.DriftDetected || len(got.DriftFunctions) != 0 {
		t.Fatalf("got %+v", got)
	}
	if got := DriftTraceInfo(DetectDrift(nil, model.Snapshot{})); got.DriftDetected {
		t.Fatalf("no baseline must not be drift: %+v", got)
	}
}

func TestDriftTraceInfoIsBoundedWhenEmitted(t *testing.T) {
	t.Parallel()
	var rep DriftReport
	for i := range 25 {
		rep.Drifts = append(rep.Drifts, Drift{Function: fmt.Sprintf("fn%02d", i), Field: "x"})
	}
	rec, ctx := telemetrytest.NewRecorder(t)
	_, end := telemetry.Start(ctx, telemetry.SpanPlan, DriftTraceInfo(rep))
	end(nil)
	v, ok := rec.One(t, telemetry.SpanPlan).Attr("plan.drift.functions")
	if !ok {
		t.Fatal("no plan.drift.functions")
	}
	list := v.AsStringSlice()
	if len(list) != telemetry.MaxListItems+1 || list[len(list)-1] != "…+5" {
		t.Fatalf("got %d items, last %q", len(list), list[len(list)-1])
	}
}

func TestIAMTraceInfoCountsAuthorizedAndRejectedRemovals(t *testing.T) {
	t.Parallel()
	pair := func(a string) IAMPair { return IAMPair{Effect: "Allow", Action: a, Resource: "*"} }
	if got := IAMTraceInfo(IAMDecision{Removed: []IAMPair{pair("s3:Get"), pair("s3:Put")}, RemovalAuthorized: true}, nil); got.IAMRemovals != 2 {
		t.Fatalf("authorized: %+v", got)
	}
	err := &IAMRemovalError{Removed: []IAMPair{pair("s3:Get")}}
	if got := IAMTraceInfo(IAMDecision{}, fmt.Errorf("wrapped: %w", err)); got.IAMRemovals != 1 {
		t.Fatalf("rejected: %+v", got)
	}
	if got := IAMTraceInfo(IAMDecision{}, ErrIAMReasonRequired); got.IAMRemovals != 0 {
		t.Fatalf("other error: %+v", got)
	}
}

func TestIAMTraceInfoOfRealRule(t *testing.T) {
	t.Parallel()
	cur := IAMPolicy{Statements: []IAMStatement{{Effect: "Allow", Actions: []string{"s3:GetObject"}, Resources: []string{"*"}}}}
	d, err := CheckIAMRule(IAMRuleInput{Current: cur, Desired: IAMPolicy{}})
	if !errors.Is(err, ErrIAMRemoval) {
		t.Fatalf("got %v", err)
	}
	if got := IAMTraceInfo(d, err); got.IAMRemovals != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestMergeTraceInfoCombinesParts(t *testing.T) {
	t.Parallel()
	got := MergeTraceInfo(
		telemetry.PlanInfo{New: 1, Unchanged: 2},
		telemetry.PlanInfo{DriftDetected: true, DriftFunctions: []string{"b", "a"}},
		telemetry.PlanInfo{IAMRemovals: 3, DriftFunctions: []string{"a", "c"}},
	)
	if got.New != 1 || got.Unchanged != 2 || got.IAMRemovals != 3 || !got.DriftDetected || fmt.Sprint(got.DriftFunctions) != "[a b c]" {
		t.Fatalf("got %+v", got)
	}
	if got := MergeTraceInfo(); fmt.Sprint(got) != fmt.Sprint(telemetry.PlanInfo{}) {
		t.Fatalf("empty: %+v", got)
	}
}

func TestPlannerRuleErrorsAreValidationClass(t *testing.T) {
	t.Parallel()
	for _, err := range []error{ErrClassifyInput, &IAMRemovalError{}, ErrIAMReasonRequired, &IAMRemovalOnlyError{}} {
		if got := telemetry.ClassifyError(err); got != telemetry.ClassValidation {
			t.Errorf("%v: class %q", err, got)
		}
	}
}
