package run

import (
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// treeAttrs are the attributes a golden of the span tree shows next to the span names.
var treeAttrs = []attribute.Key{
	attribute.Key(telemetry.AttrDeployCommand), attribute.Key(telemetry.AttrDeployOutcome),
	attribute.Key(telemetry.AttrFunctionClass), "stage.kind", "traffic.percent",
}

// resumedDeploy runs a deploy that a dead process left half done and finishes it with resume. The package carries a secret in the
// environment of the function, so a test can look for it in the spans.
func resumedDeploy(t *testing.T) *telemetrytest.Recorder {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["environment"] = set(map[string]string{"API_KEY": rSecret + "-new"})
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	e.blockHealth("a", "2")
	s, _, _ := execute(t, e, e.execInput(h, "x1"))
	e.die(s)
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })

	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	in, _ := e.resumeInput(t, h)
	if _, err := Resume(ctx, e.execDeps(), in); err != nil {
		t.Fatal(err)
	}
	return rec
}

// rolledBackDeploy runs a deploy whose new version shows errors once it has all the traffic (the bake) and is rolled back.
func rolledBackDeploy(t *testing.T) *telemetrytest.Recorder {
	t.Helper()
	_, in, _, d := strictBakeService(t, func(string) fnSeries { return fnSeries{arrive: 15 * time.Second, inv: 1000} }, 12)
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	rep, err := Deploy(ctx, d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	return rec
}

// Golden of a resume: one deploy with the takeover inside prepare, the function that was left half done, and the stages that
// were still missing. The package fetch of a resume happens before the run span, so it hangs beside it.
func TestSpanTreeOfAnInterruptedAndResumedDeploy(t *testing.T) {
	rec := resumedDeploy(t)
	want := `deploy deploy.command=resume deploy.outcome=succeeded
  deploy.finalize
  deploy.prepare
    recovery.takeover
  deploy.publish
    deploy.function
  deploy.traffic_swap
    deploy.stage stage.kind=step traffic.percent=50
    deploy.stage stage.kind=bake traffic.percent=100
recovery.package.fetch
`
	if got := rec.Tree(treeAttrs...); got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	root := rec.One(t, telemetry.SpanRun)
	root.RequireAttr(t, "deploy.request.resolution", "resume")
	root.RequireAttr(t, "deploy.op.direction", "FORWARD")
}

// Golden of a rollback: every stage of both functions up to the bake, the run ending rolled back with the rollout deciding so.
func TestSpanTreeOfARolledBackDeploy(t *testing.T) {
	rec := rolledBackDeploy(t)
	want := `deploy deploy.command=deploy deploy.outcome=rolled_back
  deploy.finalize
  deploy.prepare
  deploy.publish
    deploy.function function.class=CODE_ONLY
    deploy.function function.class=CODE_ONLY
  deploy.traffic_swap
    deploy.stage stage.kind=step traffic.percent=5
    deploy.stage stage.kind=step traffic.percent=5
    deploy.stage stage.kind=step traffic.percent=20
    deploy.stage stage.kind=step traffic.percent=20
    deploy.stage stage.kind=step traffic.percent=50
    deploy.stage stage.kind=step traffic.percent=50
    deploy.stage stage.kind=step traffic.percent=75
    deploy.stage stage.kind=step traffic.percent=75
    deploy.stage stage.kind=bake traffic.percent=100
    deploy.stage stage.kind=bake traffic.percent=100
`
	if got := rec.Tree(treeAttrs...); got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	rec.One(t, telemetry.SpanTrafficSwap).RequireAttr(t, "rollout.decision", "rollback")
}

// No value of the environment of a function reaches a span of a resumed deploy or of a rolled back one.
func TestNoSecretReachesASpanOfAResumedOrRolledBackDeploy(t *testing.T) {
	telemetrytest.AssertNoValue(t, resumedDeploy(t), rSecret)
	telemetrytest.AssertNoValue(t, rolledBackDeploy(t), rSecret)
}
