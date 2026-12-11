package telemetry_test

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const firstTP = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"

func TestSpanTreeFollowsTheCatalog(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)

	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	_, endPlan := telemetry.Start(ctx, telemetry.SpanPlan, telemetry.PlanInfo{New: 1})
	endPlan(nil)
	sctx, endStep := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateCode, Function: "api"})
	for _, p := range []telemetry.PhaseName{telemetry.PhaseIntent, telemetry.PhaseWait, telemetry.PhaseVerify, telemetry.PhaseConfirm} {
		_, endPhase := telemetry.Phase(sctx, p, telemetry.DBInfo{TransactionItems: 2})
		endPhase(nil)
	}
	endStep(nil)
	endRun(nil)

	want := `deploy
  recovery.plan
  recovery.step
    recovery.step.confirm
    recovery.step.intent
    recovery.step.verify
    recovery.step.wait
`
	if got := rec.Tree(); got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	rec.One(t, telemetry.SpanStepIntent).RequireAttr(t, "db.transaction.items", 2)
}

func TestRerunLinksToTheFirstRun(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)

	first, endFirst := telemetry.StartRun(ctx, commonRun(), "")
	tp := telemetry.TraceParent(first)
	endFirst(nil)
	if tp == "" || telemetry.TraceID(first) == "" {
		t.Fatal("a recording run must have a trace id and a traceparent")
	}

	_, endSecond := telemetry.StartRun(ctx, commonRun(), tp)
	endSecond(nil)
	_, endThird := telemetry.StartRun(ctx, commonRun(), "garbage")
	endThird(nil)

	runs := rec.Named(telemetry.SpanRun)
	if len(runs) != 3 {
		t.Fatalf("runs = %d", len(runs))
	}
	if len(runs[0].Links) != 0 {
		t.Fatal("the first run has no link")
	}
	runs[0].RequireAttr(t, "deploy.resumed", false)
	if len(runs[1].Links) != 1 || runs[1].Links[0].SpanContext.TraceID().String() != runs[0].TraceID {
		t.Fatalf("second run must link to the first: %+v", runs[1].Links)
	}
	runs[1].RequireAttr(t, "deploy.resumed", true)
	if len(runs[2].Links) != 0 {
		t.Fatal("a malformed traceparent must not produce a link")
	}
	runs[2].RequireAttr(t, "deploy.resumed", false)
	if _, ok := telemetry.LinkFromTraceParent(firstTP); !ok {
		t.Fatal("valid traceparent rejected")
	}
}

func TestEventsAreRecordedOnTheCurrentSpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)

	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	sctx, endStep := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateCode})
	telemetry.Event(sctx, telemetry.EventRetry, telemetry.Attempt(1), telemetry.BackoffMS(200), telemetry.ErrorClassOf(errThrottle()))
	telemetry.Event(sctx, telemetry.EventRetry, telemetry.Attempt(2), telemetry.BackoffMS(400), telemetry.ErrorClass("made-up"))
	telemetry.Annotate(sctx, telemetry.StepResult{Status: model.StepConfirmed, Attempts: 3, RetryCount: 2, RetryBackoffMS: 600, ThrottledCount: 2, WaitMS: 1500, WaitPolls: 4})
	endStep(nil)
	telemetry.FinishRun(ctx, telemetry.RunResult{Outcome: telemetry.OutcomeBlocked, BlockReason: model.BlockDrift, BlockStep: 7})
	endRun(nil)

	step := rec.One(t, telemetry.SpanStep)
	evs := step.EventsNamed(telemetry.EventRetry)
	if len(evs) != 2 {
		t.Fatalf("retry events = %d", len(evs))
	}
	if evs[0].Attrs["attempt"].AsInt64() != 1 || evs[0].Attrs["backoff_ms"].AsInt64() != 200 || evs[0].Attrs["error.class"].AsString() != "throttle" {
		t.Fatalf("event 0 = %+v", evs[0])
	}
	if evs[1].Attrs["error.class"].AsString() != "unknown" {
		t.Fatal("a class outside the enum must be written as unknown")
	}
	step.RequireAttr(t, "step.retry.count", 2)
	step.RequireAttr(t, "step.throttled.count", 2)
	step.RequireAttr(t, "step.wait_ms", 1500)
	step.RequireAttr(t, "step.status", "CONFIRMED")
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.outcome", "blocked")
	run.RequireAttr(t, "deploy.block.reason", "DRIFT")
	run.RequireAttr(t, "deploy.block.step", "op-42#STEP#000000000007")
	step.RequireNoAttr(t, "deploy.outcome")
}

func TestParallelRecordersDoNotMix(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"a", "b", "c", "d"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec, ctx := telemetrytest.NewRecorder(t)
			info := commonRun()
			info.Service = name
			ctx, end := telemetry.StartRun(ctx, info, "")
			_, endStep := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateCode})
			endStep(nil)
			end(nil)
			spans := rec.Spans()
			if len(spans) != 2 {
				t.Fatalf("recorder %s saw %d spans, want its own 2", name, len(spans))
			}
			for _, s := range spans {
				s.RequireAttr(t, "deploy.service", name)
			}
		})
	}
}

func TestEndIsIdempotentAndAlwaysEndsTheSpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)

	_, end := telemetry.Start(ctx, telemetry.SpanPrune)
	end(errors.New("first"))
	end(errors.New("second")) // ignored
	end(nil)
	s := rec.One(t, telemetry.SpanPrune)
	if !strings.Contains(s.String("error.message"), "first") {
		t.Fatalf("the first error wins, got %q", s.String("error.message"))
	}

	// nil error leaves the status unset (OK for Datadog).
	_, endOK := telemetry.Start(ctx, telemetry.SpanClose)
	endOK(nil)
	if got := rec.One(t, telemetry.SpanClose).StatusCode; got != codes.Unset {
		t.Fatalf("status = %v, want Unset", got)
	}
}

func TestEndWorksWithACanceledContext(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	cctx, cancel := context.WithCancel(ctx)
	cctx, end := telemetry.Start(cctx, telemetry.SpanValidate)
	cancel()
	end(cctx.Err())

	// A span below the deploy span is not marked by a cancellation alone: the deploy span decides whether the stop was a failure.
	if got := rec.One(t, telemetry.SpanValidate).StatusCode; got == codes.Error {
		t.Fatalf("a canceled inner span has status %v, want it unmarked", got)
	}
}

// The deploy span itself IS marked by a cancellation when its caller passes the error (a cut that is not a clean interrupt).
func TestCanceledDeploySpanIsAnError(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	cctx, cancel := context.WithCancel(ctx)
	cctx, end := telemetry.Start(cctx, telemetry.SpanRun)
	cancel()
	end(cctx.Err())
	rec.One(t, telemetry.SpanRun).RequireError(t, telemetry.ClassCanceled)
}

func TestDeferredEndSurvivesAPanic(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, end := telemetry.Start(ctx, telemetry.SpanObserve)
		defer end(nil)
		panic("kaboom")
	}()
	if recovered != "kaboom" {
		t.Fatalf("the panic must propagate unchanged, got %v", recovered)
	}
	s := rec.One(t, telemetry.SpanObserve) // ended: the recorder also checks at cleanup
	s.RequireError(t, telemetry.ClassUnknown)
	if !strings.Contains(s.String("error.message"), "kaboom") {
		t.Fatalf("error.message = %q", s.String("error.message"))
	}
}

func TestSetErrorKeepsTheFirstErrorAndTruncates(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)

	_, end := telemetry.Start(ctx, telemetry.SpanOnboard)
	big := strings.Repeat("é", 5000)
	end(errors.New(big))
	s := rec.One(t, telemetry.SpanOnboard)
	if n := len(s.String("error.message")); n > telemetry.MaxErrorMessageBytes {
		t.Fatalf("message not truncated: %d bytes", n)
	}
	if n := len(s.String("error.stack")); n > telemetry.MaxErrorStackBytes {
		t.Fatalf("stack not truncated: %d bytes", n)
	}
	if !strings.HasSuffix(s.String("error.message"), "[truncated]") {
		t.Fatal("a truncated message is marked")
	}
	if s.StatusDescription != telemetry.ClassUnknown {
		t.Fatalf("status description = %q: the error text must live only in error.message", s.StatusDescription)
	}
}

func TestSetErrorKeepsTheFirstErrorOnADirectCall(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, end := telemetry.Start(ctx, telemetry.SpanPrune)
	sp := trace.SpanFromContext(ctx)
	telemetry.SetError(sp, errors.New("root cause"))
	telemetry.SetError(sp, context.DeadlineExceeded)
	telemetry.SetError(nil, errors.New("nil span is ignored"))
	end(nil)
	s := rec.One(t, telemetry.SpanPrune)
	s.RequireError(t, telemetry.ClassUnknown)
	if s.String("error.message") != "root cause" {
		t.Fatalf("error.message = %q", s.String("error.message"))
	}
}

func TestPlanDriftListIsBounded(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	var names []string
	for i := 24; i >= 0; i-- { // descending: the helper must sort
		names = append(names, "fn-"+string(rune('a'+i)))
	}
	names[0] = "fn-z"
	_, end := telemetry.Start(ctx, telemetry.SpanPlan, telemetry.PlanInfo{DriftDetected: true, DriftFunctions: names})
	end(nil)
	v, ok := rec.One(t, telemetry.SpanPlan).Attr("plan.drift.functions")
	if !ok {
		t.Fatal("no drift list")
	}
	got := v.AsStringSlice()
	if len(got) != telemetry.MaxListItems+1 || got[len(got)-1] != "…+5" {
		t.Fatalf("list = %v", got)
	}
	if !sort.StringsAreSorted(got[:len(got)-1]) || got[0] != "fn-a" {
		t.Fatalf("list must be sorted: %v", got)
	}
	if names[0] != "fn-z" {
		t.Fatal("the caller's slice must not be reordered")
	}
}

func TestCorrelationHelpers(t *testing.T) {
	t.Parallel()
	_, ctx := telemetrytest.NewRecorder(t)
	ctx, end := telemetry.StartRun(ctx, commonRun(), "")
	defer end(nil)
	fields := telemetry.LogFields(ctx)
	if len(fields) != 8 || fields[0] != "trace_id" || fields[1] != telemetry.TraceID(ctx) || fields[2] != "span_id" {
		t.Fatalf("LogFields = %v", fields)
	}
	if tp := telemetry.TraceParent(ctx); !regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-0[01]$`).MatchString(tp) || !strings.Contains(tp, telemetry.TraceID(ctx)) {
		t.Fatalf("traceparent = %q", tp)
	}
}

func TestUpdateRunReachesLaterSteps(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	info := commonRun()
	info.LeaseEpoch = 0
	ctx, endRun := telemetry.StartRun(ctx, info, "")
	_, early := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepPreflight})
	early(nil)
	telemetry.UpdateRun(ctx, telemetry.RunInfo{LeaseEpoch: 9})
	_, late := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 2, Kind: model.StepUpdateCode})
	late(nil)
	endRun(nil)

	steps := rec.Named(telemetry.SpanStep)
	steps[0].RequireNoAttr(t, "deploy.lease.epoch")
	steps[1].RequireAttr(t, "deploy.lease.epoch", 9)
	rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.lease.epoch", 9)
}

// A span name is a fixed word chain; an attribute or event name is lowercase
// with dots and underscores. Nothing may repeat.
func TestCatalogNamesAreWellFormedAndUnique(t *testing.T) {
	t.Parallel()
	attrRE := regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)
	seen := map[string]string{}
	add := func(kind, n string) {
		if !attrRE.MatchString(n) || strings.ContainsAny(n, " A-Z") {
			t.Errorf("%s %q is not lowercase dotted", kind, n)
		}
		if prev, dup := seen[kind+n]; dup {
			t.Errorf("%s %q duplicated (%s)", kind, n, prev)
		}
		seen[kind+n] = n
	}
	for _, n := range telemetry.SpanNames() {
		add("span", n.String())
	}
	for _, n := range telemetry.EventNames() {
		add("event", n.String())
	}
	for _, k := range telemetry.AttrKeys() {
		add("attr", string(k))
	}
	for _, c := range telemetry.Classes() {
		add("class", c)
	}
	if len(telemetry.SpanNames()) < 20 || len(telemetry.EventNames()) != 14 || len(telemetry.Classes()) != 12 {
		t.Fatalf("catalog sizes: %d spans, %d events, %d classes", len(telemetry.SpanNames()), len(telemetry.EventNames()), len(telemetry.Classes()))
	}
}

// No exported helper takes a free string as a span, event or attribute name:
// names are typed (SpanName, EventName, PhaseName) so they cannot be built from
// data. The check reads the sources: an exported function with a string
// parameter called name, span, event or key fails the test.
func TestNoHelperAcceptsFreeStringNames(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := map[string]bool{"name": true, "span": true, "spanName": true, "event": true, "eventName": true, "key": true, "attr": true}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || !fn.Name.IsExported() {
				continue
			}
			checked++
			for _, p := range fn.Type.Params.List {
				id, isIdent := p.Type.(*ast.Ident)
				if !isIdent || id.Name != "string" {
					continue
				}
				for _, n := range p.Names {
					if forbidden[n.Name] {
						t.Errorf("%s takes a free string %q: use SpanName, EventName or a typed Attr helper", fn.Name.Name, n.Name)
					}
				}
			}
		}
	}
	if checked < 20 {
		t.Fatalf("only %d exported functions checked: is the test reading the package?", checked)
	}
}

func TestLogFieldsUseDatadogDecimalIDs(t *testing.T) {
	t.Parallel()
	tid, _ := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	sid, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled}))
	got := telemetry.LogFields(ctx)
	want := []any{
		"trace_id", "0af7651916cd43dd8448eb211c80319c", "span_id", "b7ad6b7169203331",
		"dd.trace_id", "9532127138774266268", "dd.span_id", "13235353014750950193",
	}
	if len(got) != len(want) {
		t.Fatalf("fields = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("field %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestStackIsTruncatedAndRunesAreNotSplit(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	_, end := telemetry.Start(ctx, telemetry.SpanPrune)
	deep(80, func() { end(errors.New(strings.Repeat("日本", 700))) })
	s := rec.One(t, telemetry.SpanPrune)
	stack, msg := s.String("error.stack"), s.String("error.message")
	if len(stack) > telemetry.MaxErrorStackBytes {
		t.Fatalf("stack = %d bytes", len(stack))
	}
	if len(stack) < 3000 || !strings.HasSuffix(stack, "[truncated]") {
		t.Fatalf("a deep stack must be cut and marked (len %d)", len(stack))
	}
	if !utf8.ValidString(stack) || !utf8.ValidString(msg) || len(msg) > telemetry.MaxErrorMessageBytes {
		t.Fatalf("truncation must keep valid UTF-8 within the limits (msg %d bytes)", len(msg))
	}
}

func deep(n int, f func()) {
	if n == 0 {
		f()
		return
	}
	deep(n-1, f)
}

func TestStringAttributesAreBounded(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	_, end := telemetry.Start(ctx, telemetry.SpanPlan, telemetry.FunctionName(strings.Repeat("é", 1000)))
	end(nil)
	if n := len(rec.One(t, telemetry.SpanPlan).String("function.name")); n > telemetry.MaxAttrStringBytes {
		t.Fatalf("attribute not bounded: %d", n)
	}
}

type panicAttrs struct{}

func (panicAttrs) Attrs() []telemetry.Attr { panic("attrs exploded") }

func TestHelpersSurviveNilAndPanickingAttributers(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	var nilPlan *telemetry.PlanInfo
	var nilLease *telemetry.LeaseInfo
	bad := []telemetry.Attributer{nilPlan, nilLease, panicAttrs{}, nil}

	c1, end1 := telemetry.Start(ctx, telemetry.SpanPlan, append(bad, telemetry.FunctionName("ok"))...)
	telemetry.Annotate(c1, bad...)
	telemetry.Event(c1, telemetry.EventRetry, bad...)
	c2, end2 := telemetry.Phase(c1, telemetry.PhaseWait, bad...)
	telemetry.Annotate(c2, bad...)
	end2(nil)
	end1(nil)
	rctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{}, "")
	_, endStep := telemetry.StartStep(rctx, telemetry.StepInfo{})
	endStep(nil)
	endRun(nil)

	// Every span ended (the recorder also checks it at cleanup), and the good
	// attribute next to the bad ones was kept.
	rec.One(t, telemetry.SpanPlan).RequireAttr(t, "function.name", "ok")
	rec.One(t, telemetry.SpanStepWait)
	if len(rec.Spans()) != 4 {
		t.Fatalf("spans = %d", len(rec.Spans()))
	}
}

func TestEndWithUsesTheNamedErrorAndPanics(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	failing := func() (err error) {
		_, end := telemetry.Start(ctx, telemetry.SpanPrune)
		defer telemetry.EndWith(end, &err)()
		return errors.New("late failure")
	}
	if err := failing(); err == nil {
		t.Fatal("the error must still be returned")
	}
	rec.One(t, telemetry.SpanPrune).RequireError(t, telemetry.ClassUnknown)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		var err error
		_, end := telemetry.Start(ctx, telemetry.SpanClose)
		defer telemetry.EndWith(end, &err)()
		panic("boom")
	}()
	if recovered != "boom" {
		t.Fatalf("recovered = %v", recovered)
	}
	rec.One(t, telemetry.SpanClose).RequireError(t, telemetry.ClassUnknown)
}

func TestStepAlreadyAppliedIsRecorded(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	sctx, end := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 1, Kind: model.StepUpdateCode})
	telemetry.Annotate(sctx, telemetry.StepResult{Status: model.StepConfirmed, AlreadyApplied: true})
	end(nil)
	_, end2 := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: 2, Kind: model.StepUpdateCode})
	end2(nil)
	steps := rec.Named(telemetry.SpanStep)
	steps[0].RequireAttr(t, "step.already_applied", true)
	steps[1].RequireNoAttr(t, "step.already_applied") // not annotated: no claim either way
}

func TestUpdateRunIsSafeAgainstConcurrentSteps(t *testing.T) {
	t.Parallel()
	_, ctx := telemetrytest.NewRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, commonRun(), "")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			telemetry.UpdateRun(ctx, telemetry.RunInfo{LeaseEpoch: int64(i + 1), FunctionsCount: int64(i + 1)})
		}()
		go func() {
			defer wg.Done()
			_, end := telemetry.StartStep(ctx, telemetry.StepInfo{Seq: int64(i + 1), Kind: model.StepUpdateCode})
			end(nil)
		}()
	}
	wg.Wait()
	endRun(nil)
}

func TestUpdateAndFinishRunTolerateANilContext(t *testing.T) {
	t.Parallel()
	//nolint:staticcheck // a nil context is the point of the test
	telemetry.UpdateRun(nil, telemetry.RunInfo{LeaseEpoch: 1})                         //nolint:revive
	telemetry.FinishRun(nil, telemetry.RunResult{Outcome: telemetry.OutcomeSucceeded}) //nolint:revive
	telemetry.EndWith(nil, nil)()                                                      // nil end and nil error pointer
}

func TestAttributeStringLimitsAreExact(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	exact, over := strings.Repeat("a", telemetry.MaxAttrStringBytes), strings.Repeat("a", telemetry.MaxAttrStringBytes+1)
	_, e1 := telemetry.Start(ctx, telemetry.SpanObserveFunction, telemetry.FunctionName(exact))
	e1(nil)
	_, e2 := telemetry.Start(ctx, telemetry.SpanObserveFunction, telemetry.FunctionName(over))
	e2(nil)
	got := rec.Named(telemetry.SpanObserveFunction)
	if v := got[0].String("function.name"); v != exact {
		t.Fatalf("a value of exactly the limit must not be cut (len %d)", len(v))
	}
	if v := got[1].String("function.name"); len(v) > telemetry.MaxAttrStringBytes || !strings.HasSuffix(v, "[truncated]") {
		t.Fatalf("a value over the limit must be cut and marked (len %d)", len(v))
	}
}

func TestDriftListLimitsAreExact(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	var exact []string
	for i := range telemetry.MaxListItems {
		exact = append(exact, strings.Repeat("x", 300)+string(rune('a'+i)))
	}
	_, end := telemetry.Start(ctx, telemetry.SpanPlan, telemetry.PlanInfo{DriftFunctions: exact})
	end(nil)
	v, _ := rec.One(t, telemetry.SpanPlan).Attr("plan.drift.functions")
	got := v.AsStringSlice()
	if len(got) != telemetry.MaxListItems {
		t.Fatalf("exactly MaxListItems names must be kept as they are, got %d items (last %q)", len(got), got[len(got)-1])
	}
	for _, n := range got {
		if len(n) > telemetry.MaxAttrStringBytes || strings.HasPrefix(n, "…+") {
			t.Fatalf("item %q (len %d) must be truncated, with no …+N marker", n, len(n))
		}
	}
}

func TestErrorMessageLimitIsExact(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	exact, over := strings.Repeat("m", telemetry.MaxErrorMessageBytes), strings.Repeat("m", telemetry.MaxErrorMessageBytes+1)
	_, e1 := telemetry.Start(ctx, telemetry.SpanPrune)
	e1(errors.New(exact))
	_, e2 := telemetry.Start(ctx, telemetry.SpanClose)
	e2(errors.New(over))
	if m := rec.One(t, telemetry.SpanPrune).String("error.message"); m != exact {
		t.Fatalf("a message of exactly 1024 bytes must not be cut (len %d)", len(m))
	}
	m := rec.One(t, telemetry.SpanClose).String("error.message")
	if len(m) > telemetry.MaxErrorMessageBytes || !strings.HasSuffix(m, "[truncated]") {
		t.Fatalf("a message of 1025 bytes must be cut and marked (len %d)", len(m))
	}
}
