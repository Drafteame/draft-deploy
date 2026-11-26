package recover

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const takeoverSecret = "ghp_SENTINEL_SECRET_TOKEN"

func takeoverInfo() telemetry.RunInfo {
	return telemetry.RunInfo{Service: "svc", Stage: "dev"}
}

// R2 opens recovery.run (deploy.command=takeover). recovery.takeover and the
// "takeover" event belong to R3 (CONTRACTS owners table), so none is emitted here.
func TestRunTakeoverOpensTheRunSpan(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	res, err := RunTakeover(ctx, f.st, f.gh, f.in, takeoverInfo())
	if err != nil {
		t.Fatal(err)
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.command", "takeover")
	run.RequireAttr(t, "deploy.service", "svc")
	run.RequireAttr(t, "deploy.stage", "dev")
	run.RequireAttr(t, "deploy.op.id", testOpID)
	run.RequireAttr(t, "deploy.op.kind", "DEPLOY")
	run.RequireAttr(t, "deploy.op.direction", "FORWARD")
	run.RequireAttr(t, "deploy.lease.epoch", res.Lease.Epoch)
	run.RequireAttr(t, "db.transaction.items", 3)
	run.RequireAttr(t, "db.condition_failed", false)
	if len(rec.Named(telemetry.SpanTakeover)) != 0 {
		t.Fatal("recovery.takeover is R3's span")
	}
	if len(run.EventsNamed(telemetry.EventTakeover)) != 0 {
		t.Fatal("the takeover event is R3's")
	}
	telemetrytest.AssertNoValue(t, rec, f.in.Owner.Name, f.old.Owner)
}

func TestRunTakeoverErrorClasses(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		prep    func(*takeoverFixture)
		want    error
		class   string
		outcome string
	}{
		"still running": {func(f *takeoverFixture) {
			f.gh.SetRun(takeoverRepo, 4821, 1, awsapi.RunInProgress)
			f.gh.SetCancelCompletes(false)
		},
			ErrRunStillActive, telemetry.ClassConflict, "busy"},
		"github down": {func(f *takeoverFixture) { f.gh.SetError(&HTTPError{Op: "run attempt", Status: 503}) },
			ErrCannotConfirm, telemetry.ClassServer5xx, "busy"},
		"live lease": {func(f *takeoverFixture) { f.clock.Advance(-store.LeaseDuration) },
			ErrLeaseNotExpired, telemetry.ClassConflict, "busy"},
		"bad input": {func(f *takeoverFixture) { f.in.Repo = "" },
			ErrTakeoverInput, telemetry.ClassValidation, "failed"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec, ctx := telemetrytest.NewRecorder(t)
			f := newTakeoverFixture(t, awsapi.RunCompleted)
			c.prep(f)
			if _, err := RunTakeover(ctx, f.st, f.gh, f.in, takeoverInfo()); !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			run := rec.One(t, telemetry.SpanRun)
			run.RequireError(t, c.class)
			run.RequireAttr(t, "deploy.command", "takeover")
			run.RequireAttr(t, "deploy.outcome", c.outcome)
			run.RequireNoAttr(t, "deploy.lease.epoch")
		})
	}
}

func TestRunTakeoverLostRaceMarksTheWriteAsConditionFailed(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	h := &hookStore{Store: f.st}
	reads := 0
	h.afterGetState = func() {
		if reads++; reads != 2 { // the 1st read is RunTakeover's, the 2nd is Takeover's
			return
		}
		if err := f.old.Renew(t.Context()); err != nil {
			t.Errorf("renew: %v", err)
		}
	}
	if _, err := RunTakeover(ctx, h, f.gh, f.in, takeoverInfo()); !errors.Is(err, ErrTakeoverConflict) {
		t.Fatalf("err = %v", err)
	}
	run := rec.One(t, telemetry.SpanRun)
	run.RequireError(t, telemetry.ClassConditionalFailed) // S1 classifies the refused transaction first
	run.RequireAttr(t, "db.condition_failed", true)
	run.RequireAttr(t, "db.own_write", false)
}

// The token of the real GitHub client never reaches an error nor a span.
func TestRunTakeoverNeverPutsSecretsInTheTrace(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	gh := &GitHubREST{Token: takeoverSecret, BaseURL: "http://127.0.0.1:1"} // nothing listens
	_, err := RunTakeover(ctx, f.st, gh, f.in, takeoverInfo())
	if !errors.Is(err, ErrCannotConfirm) {
		t.Fatalf("err = %v", err)
	}
	rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.command", "takeover")
	telemetrytest.AssertNoValue(t, rec, takeoverSecret)
}

func TestTakeoverErrorClassesOfCannotConfirm(t *testing.T) {
	t.Parallel()
	if got := telemetry.ClassifyError(ErrCannotConfirm); got != telemetry.ClassConflict {
		t.Fatalf("plain ErrCannotConfirm = %q", got)
	}
	_, _, err := ParseRunRef("manual")
	if got := telemetry.ClassifyError(err); got != telemetry.ClassValidation {
		t.Fatalf("malformed run id = %q", got)
	}
	cause := errors.Join(ErrCannotConfirm, &HTTPError{Op: "x", Status: 503})
	if got := telemetry.ClassifyError(cause); got != telemetry.ClassServer5xx {
		t.Fatalf("503 cause = %q", got)
	}
}
