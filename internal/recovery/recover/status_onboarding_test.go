package recover

import (
	"bytes"
	"strings"
	"testing"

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
