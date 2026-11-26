package store

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func TestResolveRequestAnnotatesRun(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		status   model.OpStatus
		resumed  bool
		wantOpID bool
	}{
		{"resume", model.OpRunning, true, true},
		{"done", model.OpSucceeded, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, _, _ := newTestStore(t)
			hash := RequestHash("run-1")
			seedRequestOp(t, s, hash, "op-X", tt.status)
			rec, ctx := telemetrytest.NewRecorder(t)
			ctx, end := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy}, "")
			if _, err := s.ResolveRequest(ctx, testPK, hash); err != nil {
				t.Fatal(err)
			}
			end(nil)
			run := rec.One(t, telemetry.SpanRun)
			run.RequireAttr(t, "deploy.request.hash", hash)
			run.RequireAttr(t, "deploy.op.id", "op-X")
			run.RequireAttr(t, "deploy.resumed", tt.resumed)
		})
	}
}

func TestResolveRequestNewOnlyWritesHash(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-1")
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, end := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy}, "")
	if _, err := s.ResolveRequest(ctx, testPK, hash); err != nil {
		t.Fatal(err)
	}
	end(nil)
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.request.hash", hash)
	run.RequireNoAttr(t, "deploy.op.id")
}

func TestRegisterRequestLoserAnnotatesWinnerOp(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-1")
	mustDo(t, s, CreateRequestWrite(testPK, hash, "op-A"))
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, end := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy}, "")
	if created, _, err := s.RegisterRequest(ctx, testPK, hash, "op-B"); err != nil || created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	end(nil)
	run := rec.One(t, telemetry.SpanRun)
	run.RequireAttr(t, "deploy.op.id", "op-A")
	run.RequireAttr(t, "deploy.resumed", false)
}

// The request id never reaches telemetry, only its hash.
func TestRequestTelemetryHasNoRequestID(t *testing.T) {
	t.Parallel()
	const secret = "secret-request-id-0xDEADBEEF"
	s, _, _ := newTestStore(t)
	hash := RequestHash(secret)
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, end := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy}, "")
	if _, _, err := s.RegisterRequest(ctx, testPK, hash, "op-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveRequest(ctx, testPK, hash); err != nil {
		t.Fatal(err)
	}
	end(nil)
	telemetrytest.AssertNoValue(t, rec, secret)
}

// Outside a run the calls emit nothing and still work.
func TestRequestTelemetryOutsideRunIsNoop(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	rec, ctx := telemetrytest.NewRecorder(t)
	if _, err := s.ResolveRequest(ctx, testPK, RequestHash("x")); err != nil {
		t.Fatal(err)
	}
	if n := len(rec.Spans()); n != 0 {
		t.Fatalf("spans = %d, want none", n)
	}
}
