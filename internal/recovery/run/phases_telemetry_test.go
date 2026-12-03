package run

import (
	"context"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"
	"go.opentelemetry.io/otel/attribute"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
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
  deploy.rollout
    deploy.stage
    deploy.stage
    deploy.stage
    deploy.stage
`, checkGradual},
		// Direct: no stages, no bake, so no stage span.
		"direct": {func(in *Input) { in.Strategy = deployer.RolloutStrategyDirect }, `deploy
  deploy.finalize
  deploy.prepare
  deploy.publish
    deploy.function function.class=CODE_AND_CONFIG
    deploy.function function.class=CODE_AND_CONFIG
  deploy.rollout
`, checkDirect},
		"direct, parallel": {func(in *Input) { in.Strategy, in.Concurrency = deployer.RolloutStrategyDirect, 4 }, `deploy
  deploy.finalize
  deploy.prepare
  deploy.publish
    deploy.function function.class=CODE_AND_CONFIG
    deploy.function function.class=CODE_AND_CONFIG
  deploy.rollout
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
	root.RequireAttr(t, "deploy.outcome", "closed")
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
		f.RequireAttr(t, "lambda.version.previous", "1") // what the alias served before the deploy
		f.RequireAttr(t, "lambda.version", "2")
	}
}

func checkGradual(t *testing.T, rec *telemetrytest.Recorder, root telemetrytest.Span) {
	requireRun(t, root, "gradual")
	requireVersions(t, rec)
	ro := rec.One(t, telemetry.SpanRollout)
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

func checkDirect(t *testing.T, rec *telemetrytest.Recorder, root telemetrytest.Span) {
	requireRun(t, root, "direct")
	requireVersions(t, rec)
	ro := rec.One(t, telemetry.SpanRollout)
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
	f.RequireAttr(t, "step.kind", string(model.StepUpdateCode)) // the failed step is the last one the function ran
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
