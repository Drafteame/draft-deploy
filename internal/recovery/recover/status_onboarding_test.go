package recover

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// onboardingState is a STATE reserved by an onboarding that died: generation 0,
// active op op-0, no OP row.
func onboardingState(av model.Availability, generation int64) model.State {
	st := statusTestState(statusTestPK("orders", "prod"), av, "op-0")
	st.Generation = generation
	return st
}

func TestStatusInterruptedOnboardingBusy(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(onboardingState(model.AvailabilityBusy, 0))

	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	const cmd = "draft-deploy resume --service-name orders --stage prod"
	if !got.InterruptedOnboarding || got.SuggestedCommand != cmd || len(got.Warnings) != 0 || got.Block != nil {
		t.Fatalf("got %+v", got)
	}
	var out bytes.Buffer
	if err := got.WriteText(&out, statusTestNow); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Onboarding:   interrupted", "Next:         " + cmd} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := got.WriteJSON(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"schemaVersion": 1`, `"interruptedOnboarding": true`, `"suggestedCommand": "` + cmd + `"`, `"operation": null`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("json lacks %q:\n%s", want, out.String())
		}
	}
}

func TestStatusInterruptedOnboardingBlocked(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(onboardingState(model.AvailabilityBlocked, 0))
	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil || !got.InterruptedOnboarding {
		t.Fatalf("err=%v got=%+v", err, got)
	}
}

// A missing OP row at generation > 0 is not an onboarding: it stays the
// warning (and, in --blocked, the entry without a reason) it was.
func TestStatusMissingOpWithGenerationIsNotAnOnboarding(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(onboardingState(model.AvailabilityBusy, 3))
	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	if got.InterruptedOnboarding || got.SuggestedCommand != "" || len(got.Warnings) != 1 {
		t.Fatalf("got %+v", got)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil || strings.Contains(out.String(), "interruptedOnboarding") {
		t.Fatalf("the field must be absent: %s", out.String())
	}
}

func TestStatusAvailableServiceHasNoOnboardingField(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(statusTestState(statusTestPK("orders", "prod"), model.AvailabilityAvailable, ""))
	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil || got.InterruptedOnboarding {
		t.Fatalf("err=%v got=%+v", err, got)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil || strings.Contains(out.String(), "interruptedOnboarding") || strings.Contains(out.String(), `"suggestedCommand"`) {
		t.Fatalf("%s", out.String())
	}
}

func TestStatusBlockedMarksInterruptedOnboardingOnlyAtGenerationZero(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(onboardingState(model.AvailabilityBlocked, 0))
	other := statusTestState(statusTestPK("billing", "prod"), model.AvailabilityBlocked, "op-gone") // generation 7, op missing
	e.put(other)

	got, err := statusReader(e).Blocked(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 2 {
		t.Fatalf("got %+v", got)
	}
	billing, orders := got.Blocked[0], got.Blocked[1]
	if billing.Service != "billing" || billing.InterruptedOnboarding {
		t.Fatalf("billing %+v", billing)
	}
	if !orders.InterruptedOnboarding || orders.Reason != "" ||
		orders.SuggestedCommand != "draft-deploy resume --service-name orders --stage prod" {
		t.Fatalf("orders %+v", orders)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil || strings.Count(out.String(), "interruptedOnboarding") != 1 {
		t.Fatalf("exactly one entry carries the field: %s", out.String())
	}
}

// liveOnboardingState is the STATE a running first deploy leaves for its whole
// window: BUSY, generation 0, op-0 without a row, and a lease that is valid.
func liveOnboardingState(av model.Availability) model.State {
	st := onboardingState(av, 0)
	st.LeaseOwner = "run-live"
	st.LeaseRunID = "1"
	st.LeaseEpoch = 1
	st.LeaseExpiresAt = statusTestNow.Add(5 * time.Minute).UnixMilli()
	return st
}

func TestStatusLiveOnboardingIsInProgressNotInterrupted(t *testing.T) {
	t.Parallel()
	for _, av := range []model.Availability{model.AvailabilityBusy, model.AvailabilityBlocked} {
		t.Run(string(av), func(t *testing.T) {
			t.Parallel()
			e := newStatusEnv(t)
			e.put(liveOnboardingState(av))
			got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
			if err != nil {
				t.Fatal(err)
			}
			if got.InterruptedOnboarding || !got.OnboardingInProgress || got.SuggestedCommand != "" || len(got.Warnings) != 0 || got.Lease == nil || got.Generation != 0 {
				t.Fatalf("got %+v", got)
			}
			var out bytes.Buffer
			if err := got.WriteText(&out, statusTestNow); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "Onboarding:   in progress") || !strings.Contains(out.String(), "Reservation:  owner run-live") {
				t.Errorf("text:\n%s", out.String())
			}
			for _, bad := range []string{"interrupted", "resume", "died", "nothing was recorded"} {
				if strings.Contains(out.String(), bad) {
					t.Errorf("text must not contain %q:\n%s", bad, out.String())
				}
			}
			out.Reset()
			if err := got.WriteJSON(&out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), `"onboardingInProgress": true`) || strings.Contains(out.String(), "interruptedOnboarding") || strings.Contains(out.String(), `"suggestedCommand"`) {
				t.Errorf("json:\n%s", out.String())
			}
		})
	}
}

func TestStatusExpiredLeaseOnboardingIsInterrupted(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	st := liveOnboardingState(model.AvailabilityBusy)
	st.LeaseExpiresAt = statusTestNow.Add(-time.Second).UnixMilli()
	e.put(st)
	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	if !got.InterruptedOnboarding || got.OnboardingInProgress || got.SuggestedCommand == "" {
		t.Fatalf("got %+v", got)
	}
	var out bytes.Buffer
	if err := got.WriteText(&out, statusTestNow); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Onboarding:   interrupted") || !strings.Contains(out.String(), "draft-deploy resume") || strings.Contains(out.String(), "died") {
		t.Errorf("text:\n%s", out.String())
	}
}

func TestStatusBlockedLiveOnboardingIsInProgress(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(liveOnboardingState(model.AvailabilityBlocked))
	got, err := statusReader(e).Blocked(t.Context())
	if err != nil || got.Count != 1 {
		t.Fatalf("err=%v got=%+v", err, got)
	}
	o := got.Blocked[0]
	if o.InterruptedOnboarding || !o.OnboardingInProgress || o.SuggestedCommand != "" || strings.Contains(o.Message, "resume") {
		t.Fatalf("entry %+v", o)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil || strings.Contains(out.String(), "interruptedOnboarding") || !strings.Contains(out.String(), `"onboardingInProgress": true`) {
		t.Fatalf("%s", out.String())
	}
}

func TestStatusBlockedExpiredLeaseOnboardingIsInterrupted(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	st := liveOnboardingState(model.AvailabilityBlocked)
	st.LeaseExpiresAt = statusTestNow.Add(-time.Second).UnixMilli()
	e.put(st)
	got, err := statusReader(e).Blocked(t.Context())
	if err != nil || got.Count != 1 || !got.Blocked[0].InterruptedOnboarding || got.Blocked[0].OnboardingInProgress || got.Blocked[0].SuggestedCommand == "" {
		t.Fatalf("err=%v got=%+v", err, got)
	}
}
