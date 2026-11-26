package run

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// A resume is one recovery.run (deploy.command=resume, linked to the first run, resolution resume) with the
// recovery.takeover span of R3 and the takeover event inside it, and the steps, validation and close of the executor. No
// value of the environment of the service reaches a span, and no span is left open (the recorder checks it).
func TestResumeTelemetry(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	s, res, _ := execute(t, e, e.execInput(h, "x1"))
	e.die(s)
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })

	rec, ctx := telemetrytest.NewRecorder(t)
	in, _ := e.resumeInput(t, h)
	if _, err := Resume(ctx, e.execDeps(), in); err != nil {
		t.Fatal(err)
	}
	st := e.state(t)

	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.command", "resume")
	run.RequireAttr(t, "deploy.service", rService)
	run.RequireAttr(t, "deploy.stage", rStage)
	run.RequireAttr(t, "deploy.op.id", res.OpID)
	run.RequireAttr(t, "deploy.op.kind", "DEPLOY")
	run.RequireAttr(t, "deploy.op.direction", "FORWARD")
	run.RequireAttr(t, "deploy.request.resolution", "resume")
	run.RequireAttr(t, "deploy.lease.epoch", st.LeaseEpoch)
	run.RequireAttr(t, "deploy.generation.closed", 2)
	run.RequireAttr(t, "deploy.outcome", "closed")
	if len(run.Links) != 0 {
		// The first run of the test has no tracer of its own, so there is nothing to link to; the link itself is G1's (TestSecondRunLinks...).
		t.Logf("links = %d", len(run.Links))
	}

	take := rec.One(t, telemetry.SpanTakeover)
	if take.ParentID != run.SpanID {
		t.Fatalf("recovery.takeover is not a child of recovery.run")
	}
	ev := take.EventsNamed(telemetry.EventTakeover)
	if len(ev) != 1 {
		t.Fatalf("takeover events = %d", len(ev))
	}
	if got := ev[0].Attrs["lease.holder.run_id"].AsString(); got != "4821/1" {
		t.Fatalf("lease.holder.run_id = %q", got)
	}
	if got := ev[0].Attrs["deploy.lease.epoch"].AsInt64(); got != st.LeaseEpoch {
		t.Fatalf("deploy.lease.epoch = %d, want %d", got, st.LeaseEpoch)
	}
	if len(rec.Named(telemetry.SpanStep)) == 0 || len(rec.Named(telemetry.SpanClose)) != 1 {
		t.Fatal("the steps and the close of the resumed operation have no spans")
	}
	telemetrytest.AssertNoValue(t, rec, rSecret, in.Owner.Name)
}

// The error path: GitHub cannot say the previous run ended. recovery.takeover ends with error.class, recovery.run ends busy,
// and nothing else was started.
func TestResumeTakeoverErrorTelemetry(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	s, _, _ := execute(t, e, e.execInput(h, "x1"))
	e.die(s)

	rec, ctx := telemetrytest.NewRecorder(t)
	in, gh := e.resumeInput(t, h)
	gh.SetError(errors.New("GitHub is down"))
	if _, err := Resume(ctx, e.execDeps(), in); !errors.Is(err, recover.ErrCannotConfirm) {
		t.Fatalf("err = %v", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.command", "resume")
	run.RequireAttr(t, "deploy.outcome", "busy")
	run.RequireError(t, telemetry.ClassConflict)
	rec.One(t, telemetry.SpanTakeover).RequireError(t, telemetry.ClassConflict)
	if n := len(rec.Named(telemetry.SpanStep)); n != 0 {
		t.Fatalf("%d step spans after a refused takeover", n)
	}
	telemetrytest.AssertNoValue(t, rec, rSecret)
}
