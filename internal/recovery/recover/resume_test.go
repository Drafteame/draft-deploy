package recover

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// CheckRelease is the commit rule of resume (CONTRACTS, "Op release SHA"): only the exact commit of the operation passes.
func TestCheckReleaseTable(t *testing.T) {
	t.Parallel()
	const a, b = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for name, tc := range map[string]struct {
		op, sha string
		wantErr bool
	}{
		"same":             {a, a, false},
		"different":        {a, b, true},
		"op empty":         {"", a, true},
		"both empty":       {"", "", true},
		"checkout empty":   {a, "", true},
		"case differs":     {a, strings.ToUpper(a), true},
		"prefix of the op": {a, a[:7], true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := CheckRelease(model.Op{ReleaseSHA: tc.op}, tc.sha)
			if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, ErrResumeWrongRelease)) {
				t.Fatalf("CheckRelease(%q, %q) = %v, want error=%v", tc.op, tc.sha, err, tc.wantErr)
			}
			if err != nil {
				if got := telemetry.ClassifyError(err); got != telemetry.ClassConflict {
					t.Fatalf("class = %q, want conflict", got)
				}
				if tc.op != "" && !strings.Contains(err.Error(), tc.op) {
					t.Fatalf("the message does not name the commit to run from: %v", err)
				}
			}
		})
	}
}

func TestCheckResumeRefusals(t *testing.T) {
	t.Parallel()
	open := model.State{Availability: model.AvailabilityBlocked, ActiveOperationID: "op-1"}
	deploy := model.Op{Kind: model.OpKindDeploy, Status: model.OpBlocked, Direction: model.DirectionForward}
	for name, tc := range map[string]struct {
		state model.State
		op    model.Op
		want  error // nil: it can be resumed
	}{
		"a blocked deploy":           {open, deploy, nil},
		"a running deploy":           {model.State{Availability: model.AvailabilityBusy, ActiveOperationID: "op-1"}, withStatus(deploy, model.OpRunning), nil},
		"a free service":             {model.State{Availability: model.AvailabilityAvailable}, model.Op{}, ErrNothingToResume},
		"no active operation":        {model.State{Availability: model.AvailabilityBlocked}, model.Op{}, ErrNothingToResume},
		"FAILED is final":            {open, model.Op{Kind: model.OpKindDeploy, Status: model.OpFailed, Direction: model.DirectionForward, FailReason: model.FailVerifiedNotApplied, FailedStep: 4}, ErrResumeOfFailedOp},
		"succeeded":                  {open, withStatus(deploy, model.OpSucceeded), ErrNothingToResume},
		"rolled back":                {open, withStatus(deploy, model.OpRolledBack), ErrNothingToResume},
		"cancelled":                  {open, withStatus(deploy, model.OpCancelled), ErrNothingToResume},
		"adopted":                    {open, withStatus(deploy, model.OpAdopted), ErrNothingToResume},
		"rolling back is R4's":       {open, withStatus(deploy, model.OpRollingBack), ErrResumeNotForward},
		"a rollback direction":       {open, model.Op{Kind: model.OpKindDeploy, Status: model.OpBlocked, Direction: model.DirectionRollback}, ErrResumeNotForward},
		"an adopt is not a deploy":   {open, model.Op{Kind: model.OpKindAdopt, Status: model.OpBlocked, Direction: model.DirectionForward}, ErrResumeNotDeploy},
		"an onboard is not a deploy": {open, model.Op{Kind: model.OpKindOnboard, Status: model.OpBlocked, Direction: model.DirectionForward}, ErrResumeNotDeploy},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := CheckResume(tc.state, tc.op)
			if tc.want == nil {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if got := telemetry.ClassifyError(err); got != telemetry.ClassConflict {
				t.Fatalf("class = %q", got)
			}
		})
	}
}

func withStatus(op model.Op, s model.OpStatus) model.Op { op.Status = s; return op }

// The message of a FAILED refusal says why it is final and how to try again.
func TestResumeOfAFailedOperationMessage(t *testing.T) {
	t.Parallel()
	err := RefuseFinalOp("op-9", model.Op{Status: model.OpFailed, FailReason: model.FailVerifiedNotApplied, FailedStep: 12})
	var refusal *ResumeRefusalError
	if !errors.As(err, &refusal) || refusal.FailedStep != 12 || refusal.FailReason != model.FailVerifiedNotApplied {
		t.Fatalf("err = %#v", err)
	}
	for _, want := range []string{"op-9", "FAILED", "VERIFIED_NOT_APPLIED", "step 12", "NEW request id"} {
		if !contains(err.Error(), want) {
			t.Fatalf("%q lacks %q", err, want)
		}
	}
}

func contains(s, sub string) bool { return len(sub) > 0 && len(s) >= len(sub) && indexOf(s, sub) >= 0 }

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestPackageHashOf(t *testing.T) {
	t.Parallel()
	got, err := PackageHashOf("s3://bucket/packages/svc/dev/abc123/manifest.json")
	if err != nil || got != "abc123" {
		t.Fatalf("hash = %q, %v", got, err)
	}
	if _, err := PackageHashOf(""); !errors.Is(err, ErrNothingToResume) {
		t.Fatalf("empty ref: %v", err)
	}
}

type opReader struct {
	op  model.Op
	err error
}

func (r opReader) GetOp(context.Context, string, string) (model.Op, error) { return r.op, r.err }

func TestIsInterruptedOnboarding(t *testing.T) {
	t.Parallel()
	busy := model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityBusy, ActiveOperationID: "op-0", Generation: 0}
	for name, tc := range map[string]struct {
		state model.State
		r     opReader
		want  bool
		err   bool
	}{
		"op-0 without a row at generation 0": {busy, opReader{err: store.ErrNotFound}, true, false},
		"the row exists":                     {busy, opReader{op: model.Op{}}, false, false},
		"generation 1 is not an onboarding":  {func() model.State { s := busy; s.Generation = 1; return s }(), opReader{err: store.ErrNotFound}, false, false},
		"available":                          {func() model.State { s := busy; s.Availability = model.AvailabilityAvailable; return s }(), opReader{err: store.ErrNotFound}, false, false},
		"no active operation":                {func() model.State { s := busy; s.ActiveOperationID = ""; return s }(), opReader{err: store.ErrNotFound}, false, false},
		"another read error":                 {busy, opReader{err: errors.New("throttled")}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := IsInterruptedOnboarding(t.Context(), tc.r, tc.state)
			if got != tc.want || (err != nil) != tc.err {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

// onboardingFixture is a STATE reserved by an onboarding of run 4821/1 that died, with the reservation expired.
func onboardingFixture(t *testing.T, run awsapi.RunStatus) *takeoverFixture {
	t.Helper()
	f := newTakeoverFixture(t, run)
	// A service that was never onboarded: replace the fixture's STATE and OP by the reservation of an onboarding.
	pk := "SERVICE#onb#us-east-1#orders#prod"
	dead, err := store.NewOwner(4821, 1, "onb")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.ReserveOnboard(t.Context(), pk, dead.Name, dead.RunID); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(store.LeaseDuration + 1e9)
	f.in.PK = pk
	return f
}

// The takeover of an interrupted onboarding has no OP to move and no step to write: one fenced write, epoch + 1, with the
// same proof as any other takeover; recovery.takeover and the takeover event carry it.
func TestResumeTakeoverOfAnInterruptedOnboarding(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := onboardingFixture(t, awsapi.RunCompleted)
	res, err := ResumeTakeover(ctx, f.st, f.gh, f.in, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.OpID != store.OnboardOpID || res.Lease == nil || res.Lease.Epoch != 2 || res.PreviousRunID != "4821/1" || res.StepSeq != 0 {
		t.Fatalf("result = %+v", res)
	}
	st, err := f.st.GetState(t.Context(), f.in.PK)
	if err != nil || st.LeaseOwner != f.in.Owner.Name || st.LeaseEpoch != 2 || st.ActiveOperationID != store.OnboardOpID || st.Generation != 0 {
		t.Fatalf("state = %+v, %v", st, err)
	}
	span := rec.One(t, telemetry.SpanTakeover)
	ev := span.EventsNamed(telemetry.EventTakeover)
	if len(ev) != 1 || ev[0].Attrs["lease.holder.run_id"].AsString() != "4821/1" || ev[0].Attrs["deploy.lease.epoch"].AsInt64() != 2 {
		t.Fatalf("takeover event = %+v", ev)
	}
	span.RequireAttr(t, "db.transaction.items", 1)
	// A second attempt of the same process (its answer was lost) writes nothing and emits no event.
	res, err = ResumeTakeover(ctx, f.st, f.gh, f.in, true)
	if err != nil || !res.Replayed || len(rec.Named(telemetry.SpanTakeover)[1].EventsNamed(telemetry.EventTakeover)) != 0 {
		t.Fatalf("replay = %+v, %v", res, err)
	}
}

func TestTakeoverOfAnInterruptedOnboardingNeedsTheProof(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prep func(*takeoverFixture)
		want error
	}{
		"the reservation has not expired": {func(f *takeoverFixture) { f.clock.Advance(-store.LeaseDuration) }, ErrLeaseNotExpired},
		"the run is still running": {func(f *takeoverFixture) {
			f.gh.SetRun(takeoverRepo, 4821, 1, awsapi.RunInProgress)
			f.gh.SetCancelCompletes(false)
		}, ErrRunStillActive},
		"GitHub does not answer": {func(f *takeoverFixture) { f.gh.SetError(errors.New("down")) }, ErrCannotConfirm},
		"it is this process's own run": {func(f *takeoverFixture) {
			o, _ := store.NewOwner(4821, 1, "again")
			f.in.Owner = o
		}, ErrTakeoverOwnRun},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := onboardingFixture(t, awsapi.RunCompleted)
			tc.prep(f)
			before, _ := f.st.GetState(t.Context(), f.in.PK)
			if _, err := TakeoverOnboarding(t.Context(), f.st, f.gh, f.in); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if after, _ := f.st.GetState(t.Context(), f.in.PK); after != before {
				t.Fatalf("a refused takeover changed STATE: %+v -> %+v", before, after)
			}
		})
	}
	// Not an onboarding: a service with an OP row is taken over by Takeover, never by this one.
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	if _, err := TakeoverOnboarding(t.Context(), f.st, f.gh, f.in); !errors.Is(err, ErrNothingToTakeOver) {
		t.Fatalf("a deploy taken over as an onboarding: %v", err)
	}
}

// The usual takeover goes through the recovery.takeover span too, with the event and the proof; an error ends the span
// with its class.
func TestResumeTakeoverOfADeployEmitsTheSpanAndTheEvent(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	res, err := ResumeTakeover(ctx, f.st, f.gh, f.in, false)
	if err != nil || res.StepSeq != 3 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	ev := rec.One(t, telemetry.SpanTakeover).EventsNamed(telemetry.EventTakeover)
	if len(ev) != 1 || ev[0].Attrs["lease.holder.run_id"].AsString() != "4821/1" || ev[0].Attrs["deploy.lease.epoch"].AsInt64() != res.Lease.Epoch {
		t.Fatalf("event = %+v", ev)
	}

	rec2, ctx2 := telemetrytest.NewRecorder(t)
	f2 := newTakeoverFixture(t, awsapi.RunInProgress)
	f2.gh.SetCancelCompletes(false)
	if _, err := ResumeTakeover(ctx2, f2.st, f2.gh, f2.in, false); !errors.Is(err, ErrRunStillActive) {
		t.Fatalf("err = %v", err)
	}
	span := rec2.One(t, telemetry.SpanTakeover)
	span.RequireError(t, telemetry.ClassConflict)
	if len(span.EventsNamed(telemetry.EventTakeover)) != 0 {
		t.Fatal("a takeover that did not happen emitted the event")
	}
}
