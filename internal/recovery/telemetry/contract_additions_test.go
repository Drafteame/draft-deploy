package telemetry_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const emailSentinel = "nico.sentinel+pii@example-corp.test"

func TestRequestResolutionIsAClosedEnum(t *testing.T) {
	t.Parallel()
	for _, r := range telemetry.Resolutions() {
		rec, ctx := telemetrytest.NewRecorder(t)
		rctx, end := telemetry.StartRun(ctx, telemetry.RunInfo{Resolution: r}, "")
		_, endStep := telemetry.StartStep(rctx, telemetry.StepInfo{Seq: 1})
		endStep(nil)
		end(nil)
		rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.request.resolution", string(r))
		rec.One(t, telemetry.SpanStep).RequireAttr(t, "deploy.request.resolution", string(r))
	}
	if got := len(telemetry.Resolutions()); got != 7 {
		t.Fatalf("resolutions = %d, want 7", got)
	}

	rec, ctx := telemetrytest.NewRecorder(t)
	rctx, end := telemetry.StartRun(ctx, telemetry.RunInfo{Resolution: "bogus"}, "")
	telemetry.UpdateRun(rctx, telemetry.RunInfo{Resolution: "also-bogus"})
	end(nil)
	rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.request.resolution", "unknown")

	// UpdateRun fills it in once S3 resolves the request.
	rec, ctx = telemetrytest.NewRecorder(t)
	rctx, end = telemetry.StartRun(ctx, telemetry.RunInfo{}, "")
	telemetry.UpdateRun(rctx, telemetry.RunInfo{Resolution: telemetry.ResolutionPackageMismatch})
	end(nil)
	rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.request.resolution", "package_mismatch")
}

func TestOutcomeCanceled(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	rctx, end := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandCancel}, "")
	telemetry.FinishRun(rctx, telemetry.RunResult{Outcome: telemetry.OutcomeCanceled})
	end(nil)
	rec.One(t, telemetry.SpanRun).RequireAttr(t, "deploy.outcome", "canceled")
}

func TestOnboardStackCheck(t *testing.T) {
	t.Parallel()
	for _, st := range []telemetry.StackState{telemetry.StackAbsent, telemetry.StackPresent, telemetry.StackUnverified} {
		rec, ctx := telemetrytest.NewRecorder(t)
		ctx, end := telemetry.Start(ctx, telemetry.SpanOnboard, telemetry.OnboardInfo{StackChecked: true, StackState: st})
		telemetry.Event(ctx, telemetry.EventOnboardStackGone)
		end(nil)
		s := rec.One(t, telemetry.SpanOnboard)
		s.RequireAttr(t, "onboard.stack.checked", true)
		s.RequireAttr(t, "onboard.stack.state", string(st))
		if len(s.Events) != 1 || s.Events[0].Name != "onboard.stack_gone" {
			t.Fatalf("events = %+v", s.Events)
		}
	}
	rec, ctx := telemetrytest.NewRecorder(t)
	_, end := telemetry.Start(ctx, telemetry.SpanOnboard, telemetry.OnboardInfo{StackState: "weird"})
	end(nil)
	s := rec.One(t, telemetry.SpanOnboard)
	s.RequireAttr(t, "onboard.stack.checked", false) // false is a filter value
	s.RequireAttr(t, "onboard.stack.state", "unknown")

	rec, ctx = telemetrytest.NewRecorder(t)
	_, end = telemetry.Start(ctx, telemetry.SpanOnboard, telemetry.OnboardInfo{})
	end(nil)
	rec.One(t, telemetry.SpanOnboard).RequireNoAttr(t, "onboard.stack.state") // empty is not written
}

func TestPackageHashConstructor(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	_, end := telemetry.Start(ctx, telemetry.SpanPackageFetch, telemetry.PackageHash("deadbeef"))
	end(nil)
	s := rec.One(t, telemetry.SpanPackageFetch)
	s.RequireAttr(t, "package.hash", "deadbeef")
	s.RequireNoAttr(t, "package.bytes")

	rec, ctx = telemetrytest.NewRecorder(t)
	_, end = telemetry.Start(ctx, telemetry.SpanPackageFetch, telemetry.PackageHash(strings.Repeat("a", telemetry.MaxAttrStringBytes+1)))
	end(nil)
	if n := len(rec.One(t, telemetry.SpanPackageFetch).String("package.hash")); n > telemetry.MaxAttrStringBytes {
		t.Fatalf("package.hash not bounded: %d", n)
	}
}

func TestActorIsAHashOrARoleNeverFreeText(t *testing.T) {
	t.Parallel()
	hashRE := regexp.MustCompile(`^sha256:[0-9a-f]{16}$`)
	h := telemetry.ActorHash(emailSentinel)
	if !hashRE.MatchString(h.String()) || strings.Contains(h.String(), "sentinel") {
		t.Fatalf("hash actor = %q", h)
	}
	if h != telemetry.ActorHash(emailSentinel) || h == telemetry.ActorHash(emailSentinel+"x") {
		t.Fatal("the hash must be stable and depend on the identity")
	}
	// Golden: pins the (public) salt. Changing it breaks correlation with past traces.
	if got := telemetry.ActorHash("x").String(); got != "sha256:9446ba32b9b30976" {
		t.Fatalf("ActorHash(x) = %q: the salt changed", got)
	}
	for r, want := range map[telemetry.Role]string{telemetry.RoleCI: "role:ci", telemetry.RoleOperator: "role:operator", telemetry.RoleAdmin: "role:admin", telemetry.RoleSystem: "role:system"} {
		if got := telemetry.ActorRole(r).String(); got != want {
			t.Fatalf("role %q = %q, want %q", r, got, want)
		}
	}
	for _, bad := range []string{emailSentinel, "jsmith", "Nico Garcia", "operator2", "CI", strings.Repeat("a", 33)} {
		if got := telemetry.ActorRole(telemetry.Role(bad)).String(); got != "unknown" {
			t.Errorf("ActorRole(%q) = %q, want unknown", bad, got)
		}
	}
	if telemetry.ActorHash("").String() != "" || telemetry.ActorRole("").String() != "" {
		t.Fatal("empty identity must give the zero Actor")
	}
}

func TestCancelAndReauthorizeCarryNoPII(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	reason := "stuck, asked by " + emailSentinel + " in ticket"
	cctx, endC := telemetry.Start(ctx, telemetry.SpanCancel, telemetry.CancelInfo{Actor: telemetry.ActorHash(emailSentinel), Reason: reason})
	_ = cctx
	endC(nil)
	_, endR := telemetry.Start(ctx, telemetry.SpanReauthorize, telemetry.ReauthorizeInfo{Actor: telemetry.ActorRole(emailSentinel), Reason: reason})
	endR(nil)

	c := rec.One(t, telemetry.SpanCancel)
	c.RequireAttr(t, "deploy.cancel.actor", telemetry.ActorHash(emailSentinel).String())
	if got := c.String("deploy.cancel.reason"); !strings.Contains(got, "stuck, asked by") || !strings.Contains(got, "[redacted]") {
		t.Fatalf("cancel reason = %q", got)
	}
	r := rec.One(t, telemetry.SpanReauthorize)
	r.RequireAttr(t, "deploy.reauthorize.actor", "unknown")
	telemetrytest.AssertNoValue(t, rec, emailSentinel, "nico.sentinel")
}

func TestReasonLimitsAreExactAndRuneSafe(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	const want = 128
	if telemetry.MaxReasonBytes != want {
		t.Fatalf("MaxReasonBytes = %d, want %d", telemetry.MaxReasonBytes, want)
	}
	exact, over := strings.Repeat("a", want), strings.Repeat("a", want+1)
	for _, r := range []string{exact, over, strings.Repeat("é", 500)} {
		_, e1 := telemetry.Start(ctx, telemetry.SpanCancel, telemetry.CancelInfo{Reason: r})
		e1(nil)
		_, e2 := telemetry.Start(ctx, telemetry.SpanReauthorize, telemetry.ReauthorizeInfo{Reason: r})
		e2(nil)
	}
	cancels, reauths := rec.Named(telemetry.SpanCancel), rec.Named(telemetry.SpanReauthorize)
	for i, spans := range [][]telemetrytest.Span{cancels, reauths} {
		key := []string{"deploy.cancel.reason", "deploy.reauthorize.reason"}[i]
		if v := spans[0].String(key); v != exact {
			t.Fatalf("%s: a value of exactly the limit must not be cut (len %d)", key, len(v))
		}
		for _, s := range spans[1:] {
			v := s.String(key)
			if len(v) > want || !strings.HasSuffix(v, "[truncated]") {
				t.Fatalf("%s: over the limit must be cut and marked (len %d)", key, len(v))
			}
			if !isValidUTF8(v) {
				t.Fatalf("%s: cut in the middle of a rune", key)
			}
		}
	}
	// Absent reason or actor: nothing is written.
	rec, ctx = telemetrytest.NewRecorder(t)
	_, end := telemetry.Start(ctx, telemetry.SpanCancel, telemetry.CancelInfo{})
	end(nil)
	rec.One(t, telemetry.SpanCancel).RequireNoAttr(t, "deploy.cancel.actor")
	rec.One(t, telemetry.SpanCancel).RequireNoAttr(t, "deploy.cancel.reason")
}

func isValidUTF8(s string) bool { return strings.ToValidUTF8(s, "�") == s }

func TestContractAdditionsSurviveNil(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	var c *telemetry.CancelInfo
	var r *telemetry.ReauthorizeInfo
	var o *telemetry.OnboardInfo
	cctx, end := telemetry.Start(ctx, telemetry.SpanCancel, c, r, o, telemetry.ReauthorizeInfo{Reason: "ok"})
	telemetry.Annotate(cctx, c, r, o)
	telemetry.Event(cctx, telemetry.EventOnboardStackGone, c, r, o)
	end(nil)
	rec.One(t, telemetry.SpanCancel).RequireAttr(t, "deploy.reauthorize.reason", "ok")
}

func TestContractAdditionsAreInTheCatalog(t *testing.T) {
	t.Parallel()
	want := []string{
		"deploy.request.resolution", "deploy.cancel.actor", "deploy.cancel.reason",
		"deploy.reauthorize.actor", "deploy.reauthorize.reason", "onboard.stack.checked", "onboard.stack.state",
	}
	have := map[string]bool{}
	for _, k := range telemetry.AttrKeys() {
		have[string(k)] = true
	}
	for _, w := range want {
		if !have[w] {
			t.Errorf("attribute %q missing from the catalog", w)
		}
	}
	found := false
	for _, e := range telemetry.EventNames() {
		found = found || e.String() == "onboard.stack_gone"
	}
	if !found {
		t.Error("event onboard.stack_gone missing from the catalog")
	}
}

func TestStepAlreadyAppliedAndWaitConstructors(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	_, endV := telemetry.Start(ctx, telemetry.SpanStepVerify, telemetry.StepAlreadyApplied(true))
	endV(nil)
	_, endW := telemetry.Start(ctx, telemetry.SpanStepWait, telemetry.StepWait(1500, 7))
	endW(nil)
	v := rec.One(t, telemetry.SpanStepVerify)
	v.RequireAttr(t, "step.already_applied", true)
	v.RequireNoAttr(t, "step.attempts") // no StepResult counters
	w := rec.One(t, telemetry.SpanStepWait)
	w.RequireAttr(t, "step.wait_ms", int64(1500))
	w.RequireAttr(t, "step.wait.polls", int64(7))

	rec, ctx = telemetrytest.NewRecorder(t)
	sctx, end := telemetry.Start(ctx, telemetry.SpanStep)
	telemetry.Event(sctx, telemetry.EventVerifyAlreadyDone, telemetry.StepAlreadyApplied(true))
	end(nil)
	ev := rec.One(t, telemetry.SpanStep).Events
	if len(ev) != 1 || ev[0].Attrs["step.already_applied"].AsBool() != true || len(ev[0].Attrs) != 1 {
		t.Fatalf("event = %+v", ev)
	}
}

func TestCapacityClassIsInTheClosedEnum(t *testing.T) {
	t.Parallel()
	if telemetry.ClassCapacity != "capacity" || !telemetry.IsClass("capacity") {
		t.Fatal("capacity must be in the closed enum")
	}
	if got := len(telemetry.Classes()); got != 12 {
		t.Fatalf("classes = %d, want 12", got)
	}
	rec, ctx := telemetrytest.NewRecorder(t)
	_, end := telemetry.Start(ctx, telemetry.SpanStepWait, telemetry.ErrorClass("capacity"))
	end(nil)
	rec.One(t, telemetry.SpanStepWait).RequireAttr(t, "error.class", "capacity")
}

// Datadog flattens dotted attribute keys into an object: a key that is also the
// prefix of another (lambda.version and lambda.version.previous) makes the first
// a string and the second a child of it, and one of the two is lost.
func TestNoAttributeKeyIsTheParentOfAnother(t *testing.T) {
	t.Parallel()
	keys := telemetry.AttrKeys()
	for _, a := range keys {
		for _, b := range keys {
			if strings.HasPrefix(string(b), string(a)+".") {
				t.Errorf("attribute %q is the parent of %q: rename one so Datadog keeps both", a, b)
			}
		}
	}
}
