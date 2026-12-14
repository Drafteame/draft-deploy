package recover

import (
	"bytes"
	"errors"
	"log"
	"log/slog"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const (
	privacyReason = "PRIVACYREASON-7f3a"
	privacyEmail  = "jane.doe@example.com"
	privacyName   = "Jane Q Doe"
)

// captureLogs sends the standard logger and the default slog handler to a
// buffer for the duration of the test. These tests are not parallel: they
// change process-wide state.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	oldLog, oldSlog, oldFlags := log.Writer(), slog.Default(), log.Flags()
	log.SetOutput(&buf)
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { log.SetOutput(oldLog); log.SetFlags(oldFlags); slog.SetDefault(oldSlog) })
	return &buf
}

// TestCancelActorAndReasonNeverReachSpansOrLogs: the reason and the identity of
// who cancels (an email-like and a name-like login in the environment) are
// written only to the OP row. No span name, attribute, event or error message,
// and no log line, carries them, on success or on any refusal. Only the hash
// of the actor is stored.
func TestCancelActorAndReasonNeverReachSpansOrLogs(t *testing.T) {
	env := func(k string) string {
		switch k {
		case "GITHUB_TRIGGERING_ACTOR":
			return privacyEmail
		case "GITHUB_ACTOR":
			return privacyName
		}
		return ""
	}
	actor := CancelActorFromEnv(env)
	forbidden := []string{privacyReason, privacyEmail, privacyName, "jane.doe", "Jane"}

	t.Run("success", func(t *testing.T) {
		logs := captureLogs(t)
		rec, ctx := telemetrytest.NewRecorder(t)
		e := newStatusEnv(t)
		pk := cancelSetup(e)
		c, _ := cancelOver(e)
		req := cancelReq(privacyReason)
		req.Actor = actor
		if _, err := c.Cancel(ctx, req); err != nil {
			t.Fatal(err)
		}
		telemetrytest.AssertNoValue(t, rec, forbidden...)
		for _, f := range forbidden {
			if strings.Contains(logs.String(), f) {
				t.Errorf("log output carries %q: %s", f, logs.String())
			}
		}
		// The positive half: the audit row has the reason and only the hash.
		op, _ := e.st.GetOp(t.Context(), pk, "op1")
		if op.CancelReason != privacyReason || op.CancelActor != actor.String() || !strings.HasPrefix(op.CancelActor, "sha256:") {
			t.Fatalf("op %+v", op)
		}
		for _, f := range forbidden[1:] {
			if strings.Contains(op.CancelActor, f) {
				t.Fatalf("cancelActor %q carries %q", op.CancelActor, f)
			}
		}
	})

	t.Run("refused with steps", func(t *testing.T) {
		logs := captureLogs(t)
		rec, ctx := telemetrytest.NewRecorder(t)
		e := newStatusEnv(t)
		pk := statusTestPK("orders", "prod")
		cancelSetup(e, statusTestStep(pk, "op1", 1, model.StepUpdateAlias, model.StepConfirmed))
		c, _ := cancelOver(e)
		req := cancelReq(privacyReason)
		req.Actor = actor
		if _, err := c.Cancel(ctx, req); !errors.Is(err, ErrCannotCancel) {
			t.Fatalf("err=%v", err)
		}
		telemetrytest.AssertNoValue(t, rec, forbidden...)
		if strings.Contains(logs.String(), privacyReason) {
			t.Errorf("log output carries the reason: %s", logs.String())
		}
	})

	t.Run("invalid reason", func(t *testing.T) {
		logs := captureLogs(t)
		rec, ctx := telemetrytest.NewRecorder(t)
		e := newStatusEnv(t)
		cancelSetup(e)
		c, _ := cancelOver(e)
		req := cancelReq(privacyReason + "\n" + privacyEmail)
		req.Actor = actor
		if _, err := c.Cancel(ctx, req); !errors.Is(err, ErrCancelInput) {
			t.Fatalf("err=%v", err)
		}
		telemetrytest.AssertNoValue(t, rec, forbidden...)
		for _, f := range forbidden {
			if strings.Contains(logs.String(), f) {
				t.Errorf("log output carries %q: %s", f, logs.String())
			}
		}
	})
}
