package run

import (
	"context"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// deployTree runs a deploy that changes code and configuration of two functions
// and returns the span tree it exports by default (the phase model).
func deployTree(t *testing.T, tweak func(*Input)) (*telemetrytest.Recorder, string) {
	t.Helper()
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	s := newSeq(t, 3)
	cfg := baseConfig()
	cfg["timeout"] = set(30)
	h := s.e.uploadPkg(i64(s.e.cbvState(t).generation), pkgFn{key: "a", code: "code-a2", config: cfg}, pkgFn{key: "b", code: "code-b2", config: cfg})
	in := withRequest(s.e.execInput(h, "x-tree"), "req-tree")
	in.KeepVersions = s.keep
	in.ReleaseID = "sha-tree"
	if tweak != nil {
		tweak(&in)
	}
	d := s.e.cbvDeps(cbvTraffic(0))
	d.Clients.Aliases = seqAliases{s.e.lam}
	rep, err := Deploy(ctx, d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy: %v, %+v", err, rep)
	}
	return rec, rec.Tree(attribute.Key(telemetry.AttrFunctionClass))
}

// Golden: the names of the spans a deploy exports. Nothing hangs from the run
// but the phases; a step, a ledger write or an AWS call is never a span.
func TestDeployExportsThePhaseTree(t *testing.T) {
	cases := map[string]struct {
		tweak func(*Input)
		want  string
		check func(*testing.T, *telemetrytest.Recorder, telemetrytest.Span)
	}{
		// One function at a time, two stages and a bake: a stage span per function and stage.
		"gradual": {nil, `deploy
  deploy.finalize
  deploy.prepare
  deploy.publish
    deploy.function function.class=CODE_AND_CONFIG
    deploy.function function.class=CODE_AND_CONFIG
  deploy.traffic_swap
    deploy.stage
    deploy.stage
    deploy.stage
    deploy.stage
`, checkGradual},
		// Steps 10 and 50, then the bake at 100: three stage spans per function.
		"gradual 10, 50, bake": {func(in *Input) {
			hold := 60
			r, err := strategy.Resolve("dev", nil, strategy.Flags{Strategy: "gradual", Steps: []int{10, 50}, StepSeconds: &hold, BakeSeconds: &hold})
			if err != nil {
				panic(err)
			}
			in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyGradual, r.Policy()
		}, `deploy
  deploy.finalize
  deploy.prepare
  deploy.publish
    deploy.function function.class=CODE_AND_CONFIG
    deploy.function function.class=CODE_AND_CONFIG
  deploy.traffic_swap
    deploy.stage
    deploy.stage
    deploy.stage
    deploy.stage
    deploy.stage
    deploy.stage
`, checkGradual3},
		// Direct: no stages, no bake, so no stage span.
		"direct": {func(in *Input) { in.Strategy = deployer.RolloutStrategyDirect }, `deploy
  deploy.finalize
  deploy.prepare
  deploy.publish
    deploy.function function.class=CODE_AND_CONFIG
    deploy.function function.class=CODE_AND_CONFIG
  deploy.traffic_swap
`, checkDirect},
		"direct, parallel": {func(in *Input) { in.Strategy, in.Concurrency = deployer.RolloutStrategyDirect, 4 }, `deploy
  deploy.finalize
  deploy.prepare
  deploy.publish
    deploy.function function.class=CODE_AND_CONFIG
    deploy.function function.class=CODE_AND_CONFIG
  deploy.traffic_swap
`, checkDirect},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rec, got := deployTree(t, c.tweak)
			if got != c.want {
				t.Fatalf("tree:\n%s\nwant:\n%s", got, c.want)
			}
			root := rec.One(t, telemetry.SpanRun)
			for _, k := range rec.Children(root) {
				if !strings.HasPrefix(k.Name, "deploy.") {
					t.Errorf("%s hangs from the run span", k.Name)
				}
			}
			requireCovers(t, rec, root)
			requireOrdered(t, rec)
			c.check(t, rec, root)
		})
	}
}

// requireRun checks what the root says about the run, whatever the strategy.
func requireRun(t *testing.T, root telemetrytest.Span, strategy string) {
	t.Helper()
	root.RequireAttr(t, "deploy.strategy", strategy)
	root.RequireAttr(t, "deploy.service", "svc")
	root.RequireAttr(t, "deploy.stage", "dev")
	root.RequireAttr(t, "deploy.release.id", "sha-tree") // the commit
	root.RequireAttr(t, "deploy.outcome", "succeeded")
	root.RequireAttr(t, "deploy.generation.closed", int64(2))
	root.RequireAttr(t, "deploy.functions.count", int64(2))
	root.RequireAttr(t, "deploy.functions.code_and_config", int64(2))
}

// requireVersions checks that every function span shows the move "1 -> 2".
func requireVersions(t *testing.T, rec *telemetrytest.Recorder) {
	t.Helper()
	fns := rec.Named(telemetry.SpanFunction)
	if len(fns) != 2 {
		t.Fatalf("%d function spans, want 2", len(fns))
	}
	for _, f := range fns {
		f.RequireAttr(t, "lambda.previous_version", "1") // what the alias served before the deploy
		f.RequireAttr(t, "lambda.version", "2")
	}
}

// requireLive checks that the deploy got live: the time to live is inside the span and deploy.live is the event at that instant.
func requireLive(t *testing.T, root telemetrytest.Span) {
	t.Helper()
	v, ok := root.Attr("deploy.time_to_live_ms")
	if !ok {
		t.Fatalf("deploy has no deploy.time_to_live_ms: %v", root.Attrs)
	}
	if ms := v.AsInt64(); ms < 0 || ms > root.End.Sub(root.Start).Milliseconds() {
		t.Errorf("time_to_live_ms = %d, the deploy lasted %s", ms, root.End.Sub(root.Start))
	}
	if n := len(root.EventsNamed(telemetry.EventLive)); n != 1 {
		t.Errorf("deploy.live events = %d, want 1", n)
	}
}

func checkGradual(t *testing.T, rec *telemetrytest.Recorder, root telemetrytest.Span) {
	requireRun(t, root, "gradual")
	requireVersions(t, rec)
	requireLive(t, root)
	ro := rec.One(t, telemetry.SpanTrafficSwap)
	ro.RequireAttr(t, "rollout.decision", "promote")
	ro.RequireAttr(t, "rollout.preflight.ok", int64(2)) // one per function
	ro.RequireAttr(t, "rollout.preflight.failed", int64(0))
	ro.RequireAttr(t, "rollout.pings.failed", int64(0))
	var percents []int64
	kinds := map[string]int{}
	for _, st := range rec.Named(telemetry.SpanStage) {
		v, _ := st.Attr("traffic.percent")
		percents = append(percents, v.AsInt64())
		kinds[st.String("stage.kind")]++
		st.RequireAttr(t, "validation.decision", "promote")
		st.RequireAttr(t, "validation.invocations", int64(1000))
		st.RequireAttr(t, "validation.window_s", int64(120))
		st.RequireAttr(t, "validation.error_rate", float64(0))
		st.RequireAttr(t, "validation.threshold", 0.0075)
	}
	if kinds["step"] != 2 || kinds["bake"] != 2 {
		t.Errorf("stage kinds = %v, want 2 step and 2 bake", kinds)
	}
	sort.Slice(percents, func(i, j int) bool { return percents[i] < percents[j] })
	if want := []int64{50, 50, 100, 100}; !slices.Equal(percents, want) {
		t.Errorf("traffic.percent = %v, want %v", percents, want)
	}
}

// checkGradual3: steps 10 and 50 and the bake at 100, for each of the two
// functions, every stage with its traffic, its kind and its validation.
func checkGradual3(t *testing.T, rec *telemetrytest.Recorder, root telemetrytest.Span) {
	requireRun(t, root, "gradual")
	ro := rec.One(t, telemetry.SpanTrafficSwap)
	ro.RequireAttr(t, "rollout.decision", "promote")
	if v, ok := ro.Attr("rollout.pings.wait_ms"); !ok || v.AsInt64() <= 0 { // the holds between pings, told apart from the invokes
		t.Errorf("rollout.pings.wait_ms = %v, want the time slept between pings", v)
	}
	perFunction := map[string]map[int64]string{} // function -> percent -> stage.kind
	for _, st := range rec.Named(telemetry.SpanStage) {
		v, _ := st.Attr("traffic.percent")
		fn := st.String("function.name")
		if perFunction[fn] == nil {
			perFunction[fn] = map[int64]string{}
		}
		perFunction[fn][v.AsInt64()] = st.String("stage.kind")
		st.RequireAttr(t, "validation.decision", "promote")
		if _, ok := st.Attr("validation.window_s"); !ok {
			t.Errorf("the stage at %d%% has no validation.window_s: %v", v.AsInt64(), st.Attrs)
		}
	}
	want := map[int64]string{10: "step", 50: "step", 100: "bake"}
	if len(perFunction) != 2 {
		t.Fatalf("stages of %d functions, want 2: %v", len(perFunction), perFunction)
	}
	for fn, got := range perFunction {
		if !maps.Equal(got, want) {
			t.Errorf("stages of %s = %v, want %v", fn, got, want)
		}
	}
}

func checkDirect(t *testing.T, rec *telemetrytest.Recorder, root telemetrytest.Span) {
	requireRun(t, root, "direct")
	requireVersions(t, rec)
	ro := rec.One(t, telemetry.SpanTrafficSwap)
	ro.RequireAttr(t, "rollout.decision", "promote")
	ro.RequireAttr(t, "rollout.preflight.ok", int64(2))
	ro.RequireAttr(t, "rollout.pings.failed", int64(0))
	if v, ok := ro.Attr("rollout.pings.ok"); !ok || v.AsInt64() < 2 { // the final pings of both functions, no span
		t.Errorf("rollout.pings.ok = %v, want at least one ping per function", v)
	}
	if n := len(rec.Named(telemetry.SpanStage)); n != 0 {
		t.Errorf("a direct rollout has %d deploy.stage spans, want none", n)
	}
}

// failCodeLambda refuses the code update of one function with a definite error.
type failCodeLambda struct {
	awsapi.Lambda
	name string
}

func (l failCodeLambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	if aws.ToString(in.FunctionName) == l.name {
		return nil, &smithy.GenericAPIError{Code: "InvalidParameterValueException", Message: "bad package", Fault: smithy.FaultClient}
	}
	return l.Lambda.UpdateFunctionCode(ctx, in, o...)
}

// Golden of a failed publish: the failed step and its error hang from the
// deploy.function of THAT function (not only from the run); the function that
// published before it keeps a clean span and its own rollout.
func TestFailedPublishStaysInTheFunctionSpan(t *testing.T) {
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	s := newSeq(t, 3)
	cfg := baseConfig()
	cfg["timeout"] = set(30)
	h := s.e.uploadPkg(i64(s.e.cbvState(t).generation), pkgFn{key: "a", code: "code-a2", config: cfg}, pkgFn{key: "b", code: "code-b2", config: cfg})
	in := withRequest(s.e.execInput(h, "x-fail"), "req-fail")
	in.KeepVersions = s.keep
	d := s.e.cbvDeps(cbvTraffic(0))
	d.Clients.Aliases = seqAliases{s.e.lam}
	d.Clients.Lambda = failCodeLambda{Lambda: d.Clients.Lambda, name: s.e.names["b"]}
	rep, err := Deploy(ctx, d, in)
	if err == nil && rep.Result == string(model.OpSucceeded) {
		t.Fatalf("the deploy succeeded, want a failed publish: %+v", rep)
	}

	var failed, ok []telemetrytest.Span
	for _, f := range rec.Named(telemetry.SpanFunction) {
		if f.String("function.name") == s.e.names["b"] {
			failed = append(failed, f)
		} else {
			ok = append(ok, f)
		}
	}
	if len(failed) != 1 || len(ok) != 1 {
		t.Fatalf("function spans: %d failed, %d ok, want one each:\n%s", len(failed), len(ok), rec.Tree())
	}
	f := failed[0]
	f.RequireNoAttr(t, "step.kind") // a function is not a step: the last step is not its identity
	f.RequireNoAttr(t, "step.seq")
	if v, has := f.Attr("error.type"); !has || v.AsString() == "" {
		t.Errorf("deploy.function of the failed function has no error.type: %v", f.Attrs)
	}
	if v, has := f.Attr("error.message"); !has || v.AsString() == "" {
		t.Errorf("deploy.function of the failed function has no error.message: %v", f.Attrs)
	}
	ok[0].RequireNoAttr(t, "error.message")
	// One function at a time: a was published and rolled out (two stages) before b failed.
	if n := len(rec.Named(telemetry.SpanStage)); n != 2 {
		t.Errorf("%d deploy.stage spans, want the 2 of the function that published", n)
	}
}

// requireCovers checks that a parent span lasts at least as long as each of its
// children: a phase covers its functions and stages.
func requireCovers(t *testing.T, rec *telemetrytest.Recorder, parent telemetrytest.Span) {
	t.Helper()
	for _, c := range rec.Children(parent) {
		if c.Start.Before(parent.Start) || c.End.After(parent.End) {
			t.Errorf("%s [%s .. %s] is not inside %s [%s .. %s]", c.Name,
				c.Start.Format("15:04:05.000000"), c.End.Format("15:04:05.000000"),
				parent.Name, parent.Start.Format("15:04:05.000000"), parent.End.Format("15:04:05.000000"))
		}
		requireCovers(t, rec, c)
	}
}

// Golden of a preflight failure in one function of four (the shape of a real
// failed deploy): the error is in deploy, in deploy.traffic_swap, where it happened,
// and in the deploy.function of the function that failed; the phases that
// worked are clean, and a phase carries no attribute of a step or of a function.
func TestPreflightFailureOfOneFunctionOfFour(t *testing.T) {
	telemetry.SetToolVersion("test-1.2.3") // the binary sets it at start (cmd/commands)
	t.Cleanup(func() { telemetry.SetToolVersion("") })
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	e := newEnv(t)
	for _, k := range []string{"a", "b", "c", "d"} {
		e.serverlessFn(k, "code-"+k)
	}
	e.seedService()
	h := e.uploadPkg(i64(e.cbvState(t).generation),
		pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"}, pkgFn{key: "c", code: "code-c2"}, pkgFn{key: "d", code: "code-d2"})
	e.failHealth("c", "2")
	in := e.execInput(h, "x-pre")
	in.RequestID = "req-pre"
	in.Concurrency = 4
	in.ReleaseID = "sha-pre"
	rep, err := Deploy(ctx, e.cbvDeps(cbvTraffic(0)), in)
	if err == nil || rep.ExitCode == ExitOK {
		t.Fatalf("the deploy did not fail: %v, %+v", err, rep)
	}

	root := rec.One(t, telemetry.SpanRun)
	root.RequireAttr(t, "deploy.tool.version", "test-1.2.3")
	root.RequireNoAttr(t, "deploy.time_to_live_ms") // it never got live
	if n := len(root.EventsNamed(telemetry.EventLive)); n != 0 {
		t.Errorf("deploy.live events = %d on a deploy that did not get live", n)
	}
	if root.StatusCode != codes.Error {
		t.Errorf("deploy status = %v, want error", root.StatusCode)
	}
	prepare := rec.One(t, telemetry.SpanPrepare)
	publish := rec.One(t, telemetry.SpanPublish)
	rollout := rec.One(t, telemetry.SpanTrafficSwap)
	for _, ph := range []telemetrytest.Span{prepare, publish} {
		if ph.StatusCode == codes.Error {
			t.Errorf("%s has an error: %v", ph.Name, ph.Attrs)
		}
	}
	if fin := rec.Named(telemetry.SpanFinalize); len(fin) > 0 && fin[0].StatusCode == codes.Error {
		t.Errorf("deploy.finalize has an error")
	}
	// A phase carries phase attributes only.
	for _, ph := range []telemetrytest.Span{prepare, publish, rollout} {
		for k := range ph.Attrs {
			for _, bad := range []string{"function.", "lambda.", "step.seq", "step.kind", "db.", "validation."} {
				if strings.HasPrefix(k, bad) {
					t.Errorf("%s carries %s, an attribute of a step or a function", ph.Name, k)
				}
			}
		}
	}
	// The rollout is where it happened.
	if rollout.StatusCode != codes.Error {
		t.Errorf("deploy.traffic_swap has no error")
	}
	rollout.RequireAttr(t, "rollout.decision", "rollback")
	rollout.RequireAttr(t, "rollout.preflight.failed", int64(1))
	// Four functions, one failed: the one whose preflight failed.
	var failed []telemetrytest.Span
	fns := rec.Named(telemetry.SpanFunction)
	// A function whose preflight had not started when the first one failed has nothing to say: up to four spans, whichever
	// lanes got to run (the order of the lanes is the scheduler's).
	if len(fns) < 1 || len(fns) > 4 {
		t.Fatalf("%d function spans, want 1 to 4:\n%s", len(fns), rec.Tree())
	}
	for _, f := range fns {
		if f.StatusCode == codes.Error {
			failed = append(failed, f)
			continue
		}
		f.RequireNoAttr(t, "error.message")
	}
	if len(failed) != 1 {
		t.Fatalf("%d function spans with an error, want 1", len(failed))
	}
	f := failed[0]
	f.RequireAttr(t, "function.name", e.names["c"])
	f.RequireNoAttr(t, "step.kind")
	f.RequireNoAttr(t, "step.seq")
	f.RequireAttr(t, "lambda.version", "2")
	f.RequireAttr(t, "lambda.previous_version", "1")
	if v, ok := f.Attr("error.message"); !ok || v.AsString() == "" {
		t.Errorf("the failed function has no error.message: %v", f.Attrs)
	}
	// Time: a phase covers its children and prepare does not run into what comes after it.
	requireCovers(t, rec, root)
	for _, fn := range fns {
		if prepare.End.After(fn.Start) {
			t.Errorf("deploy.prepare ends at %s, after %s starts at %s", prepare.End.Format("15:04:05.000000"), fn.Name, fn.Start.Format("15:04:05.000000"))
		}
	}
}

// requireOrdered: what happens after a phase is not part of it. Prepare ends
// before publish and the functions start, and finalize starts after the rollout.
func requireOrdered(t *testing.T, rec *telemetrytest.Recorder) {
	t.Helper()
	prepare := rec.One(t, telemetry.SpanPrepare)
	for _, name := range []telemetry.SpanName{telemetry.SpanPublish, telemetry.SpanFunction, telemetry.SpanTrafficSwap, telemetry.SpanFinalize} {
		for _, sp := range rec.Named(name) {
			if prepare.End.After(sp.Start) {
				t.Errorf("deploy.prepare ends at %s, after %s starts at %s", prepare.End.Format("15:04:05.000000"), sp.Name, sp.Start.Format("15:04:05.000000"))
			}
		}
	}
	if fin := rec.Named(telemetry.SpanFinalize); len(fin) > 0 {
		for _, ro := range rec.Named(telemetry.SpanTrafficSwap) {
			if ro.End.After(fin[0].End) {
				t.Errorf("deploy.traffic_swap ends at %s, after deploy.finalize ends at %s", ro.End.Format("15:04:05.000000"), fin[0].End.Format("15:04:05.000000"))
			}
		}
	}
}

// A function that is deleted is a deploy.function too (class DELETE), under the
// finalize where the delete happens; the run keeps the count of deletes.
func TestDeleteIsAFunctionSpan(t *testing.T) {
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("old", "code-old")
	e.seedService()
	h := e.uploadPkg(i64(e.cbvState(t).generation), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x-del")
	in.RequestID = "req-del"
	rep, err := Deploy(ctx, e.cbvDeps(cbvTraffic(0)), in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy: %v, %+v", err, rep)
	}

	var del []telemetrytest.Span
	for _, f := range rec.Named(telemetry.SpanFunction) {
		if f.String("function.class") == "DELETE" {
			del = append(del, f)
		}
	}
	if len(del) != 1 {
		t.Fatalf("%d DELETE function spans, want 1:\n%s", len(del), rec.Tree(attribute.Key(telemetry.AttrFunctionClass)))
	}
	del[0].RequireAttr(t, "function.name", e.names["old"])
	del[0].RequireNoAttr(t, "error.message")
	under := false
	for _, c := range rec.Children(rec.One(t, telemetry.SpanFinalize)) {
		under = under || c.SpanID == del[0].SpanID
	}
	if !under {
		t.Errorf("the DELETE function does not hang from deploy.finalize:\n%s", rec.Tree(attribute.Key(telemetry.AttrFunctionClass)))
	}
	rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.outcome", "succeeded")
	requireCovers(t, rec, rec.One(t, telemetry.SpanRun))
	requireOrdered(t, rec)
}

// Golden of the metadata: the run says which release, who and where; each
// function says what changes (names only: the values of the environment never
// reach a span), what it will be and how its health answered.
func TestRunAndFunctionMetadata(t *testing.T) {
	const secret = "secret-sentinel-9f3c"
	telemetry.SetToolVersion("v1.2.3+abc1234")
	t.Cleanup(func() { telemetry.SetToolVersion("") })
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	s := newSeq(t, 3)
	cfg := baseConfig()
	cfg["timeout"] = set(30)
	cfg["memorySize"] = set(256)
	cfg["environment"] = set(map[string]any{"FEATURE_FLAG": secret, "LOG_LEVEL": "debug"})
	cfg["events"] = set([]any{map[string]any{"httpApi": map[string]any{"path": "/x", "method": "GET"}}})
	h := s.e.uploadPkg(i64(s.e.cbvState(t).generation), pkgFn{key: "a", code: "code-a2", config: cfg}, pkgFn{key: "b", code: "code-b2", config: cfg})
	in := withRequest(s.e.execInput(h, "x-meta"), "req-meta")
	in.KeepVersions = s.keep
	in.ReleaseVersion, in.Actor = "v9.9.9-rc1", "octocat"
	d := s.e.cbvDeps(cbvTraffic(0))
	d.Clients.Aliases = seqAliases{s.e.lam}
	if rep, err := Deploy(ctx, d, in); err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy: %v, %+v", err, rep)
	}

	root := rec.One(t, telemetry.SpanRun)
	root.RequireAttr(t, "deploy.release.version", "v9.9.9-rc1")
	root.RequireAttr(t, "deploy.actor", "octocat")
	root.RequireAttr(t, "aws.account_id", rAccount)
	root.RequireAttr(t, "deploy.tool.version", "v1.2.3+abc1234")

	fns := rec.Named(telemetry.SpanFunction)
	if len(fns) != 2 {
		t.Fatalf("%d function spans, want 2:\n%s", len(fns), rec.Tree())
	}
	for _, f := range fns {
		got := func(k string) []string {
			v, ok := f.Attr(k)
			if !ok {
				t.Errorf("%s has no %s: %v", f.String("function.name"), k, f.Attrs)
				return nil
			}
			return v.AsStringSlice()
		}
		if fields := got("function.changed_fields"); !slices.Contains(fields, "timeout") || !slices.Contains(fields, "memorySize") || !slices.Contains(fields, "environment") {
			t.Errorf("function.changed_fields = %v, want timeout, memorySize and environment", fields)
		}
		if keys := got("function.changed_env_keys"); !slices.Equal(keys, []string{"API_KEY", "FEATURE_FLAG", "LOG_LEVEL"}) { // API_KEY is removed, the other two are new
			t.Errorf("function.changed_env_keys = %v, want the names only", keys)
		}
		f.RequireAttr(t, "lambda.memory_mb", int64(256))
		f.RequireAttr(t, "lambda.timeout_s", int64(30))
		f.RequireAttr(t, "lambda.runtime", "provided.al2023")
		f.RequireAttr(t, "lambda.architecture", "arm64")
		f.RequireAttr(t, "function.trigger", "http")
		if v, ok := f.Attr("rollout.pings.ok"); !ok || v.AsInt64() < 1 {
			t.Errorf("%s: rollout.pings.ok = %v, want the pings of this function", f.String("function.name"), v)
		}
		f.RequireAttr(t, "rollout.pings.failed", int64(0))
		if v, ok := f.Attr("validation.healthcheck.status"); !ok || v.AsInt64() != 200 {
			t.Errorf("%s: validation.healthcheck.status = %v, want its preflight health", f.String("function.name"), v)
		}
		if _, ok := f.Attr("validation.healthcheck.latency_ms"); !ok {
			t.Errorf("%s has no validation.healthcheck.latency_ms", f.String("function.name"))
		}
	}
	// No value of the environment reaches any span, attribute or event.
	for _, sp := range rec.Spans() {
		for k, v := range sp.Attrs {
			if strings.Contains(v.Emit(), secret) {
				t.Errorf("%s carries the value of an environment variable in %s", sp.Name, k)
			}
		}
	}
}
