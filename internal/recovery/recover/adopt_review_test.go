package recover

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Rule: an alias that splits traffic (a canary at 90/10) is not adopted: a future
// rollback would restore that split.
func TestAdoptRefusesAWeightedAlias(t *testing.T) {
	t.Parallel()
	for name, routing := range map[string]map[string]float64{
		"canary 90/10":    {"8": 0.9, "7": 0.1},
		"single, partial": {"8": 0.5},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptFixture(t, true)
			f.aws.before = func(_ int, s *model.Snapshot) {
				fn := s.Functions["api"]
				fn.AliasRouting = routing
				s.Functions["api"] = fn
			}
			l := f.takeLease("exec-2")
			f.db.writes.Store(0)
			if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptIncomplete) || !strings.Contains(err.Error(), "splits traffic") {
				t.Fatalf("err=%v", err)
			}
			f.untouchedBy(t, model.AvailabilityBlocked)
		})
	}
}

// Rule: a baseline with no function in it is not adopted.
func TestAdoptRefusesAnEmptyBaseline(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	f.aws.before = func(_ int, s *model.Snapshot) {
		s.Functions["api"] = model.FunctionSnapshot{Name: "svc-dev-api", Exists: false}
	}
	l := f.takeLease("exec-2")
	f.db.writes.Store(0)
	if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptIncomplete) || !strings.Contains(err.Error(), "empty baseline") {
		t.Fatalf("err=%v", err)
	}
	f.untouchedBy(t, model.AvailabilityBlocked)
}

// Rule: the actor is a GitHub login; the reason has a visible character.
func TestAdoptValidatesActorAndVisibleReason(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	lease := f.takeLease("exec-2")
	f.db.calls.Store(0)
	f.db.writes.Store(0)
	d := f.deps
	d.Store = forbidStore{AdoptStore: f.st, t: t}
	for name, mutate := range map[string]func(*AdoptInput){
		"actor with a space":       func(in *AdoptInput) { in.Actor = "bad actor" },
		"actor with a newline":     func(in *AdoptInput) { in.Actor = "octo\ncat" },
		"actor with punctuation":   func(in *AdoptInput) { in.Actor = "octo!cat" },
		"actor starting with '-'":  func(in *AdoptInput) { in.Actor = "-octocat" },
		"actor too long":           func(in *AdoptInput) { in.Actor = strings.Repeat("a", 40) },
		"actor with unicode":       func(in *AdoptInput) { in.Actor = "októcat" },
		"reason: zero-width space": func(in *AdoptInput) { in.Reason = "\u200b" },
		"reason: format chars":     func(in *AdoptInput) { in.Reason = " \u200b\u2060\ufeff\u200d " },
		"reason: control chars":    func(in *AdoptInput) { in.Reason = "\x00\x07" },
	} {
		t.Run(name, func(t *testing.T) {
			in := f.input(lease)
			mutate(&in)
			if _, err := Adopt(t.Context(), d, in); !errors.Is(err, ErrAdoptInput) {
				t.Fatalf("err=%v", err)
			}
		})
	}
	if f.db.calls.Load() != 0 || f.aws.callCount() != 0 {
		t.Fatal("something was read")
	}
	for _, ok := range []string{"octocat", "dependabot[bot]", "user_name-1", "a"} {
		if !ValidAdoptActor(ok) {
			t.Errorf("%q must be a valid actor", ok)
		}
	}
	if hasVisibleChar("\u200b") || !hasVisibleChar("\u200bx") {
		t.Fatal("hasVisibleChar")
	}
}

// Rule: a lease that expired (nobody took it, STATE still names us) never observes
// AWS or writes a baseline: Guard, not GuardWrite, stands in front of the reads.
func TestAdoptWithAnExpiredLeaseDoesNotObserveOrPut(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	l := f.takeLease("exec-2")
	f.clock.Advance(store.LeaseDuration + time.Minute)
	f.db.writes.Store(0)
	if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptLease) || !errors.Is(err, store.ErrLeaseExpired) {
		t.Fatalf("err=%v", err)
	}
	if f.aws.callCount() != 0 {
		t.Fatalf("AWS was observed %d times", f.aws.callCount())
	}
	f.untouchedBy(t, model.AvailabilityBlocked)
}

// Rule: Adopt itself (without the refusals of the command) refuses an active
// operation that is final, saying so: FAILED changed no traffic, the others are done.
func TestAdoptRefusesAFinalActiveOperationOnItsOwn(t *testing.T) {
	t.Parallel()
	for status, want := range map[model.OpStatus]string{
		model.OpFailed: "changed no traffic", model.OpSucceeded: "already SUCCEEDED", model.OpAdopted: "already ADOPTED",
		model.OpCancelled: "already CANCELLED", model.OpRolledBack: "already ROLLED_BACK",
	} {
		t.Run(string(status), func(t *testing.T) {
			f := newAdoptFixture(t, true)
			l := f.takeLease("exec-2")
			if err := f.st.Do(t.Context(), store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, f.op(testOpID).Revision,
				[]store.Change{store.Set("status", status)})); err != nil {
				t.Fatal(err)
			}
			f.db.writes.Store(0)
			if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrNotAdoptable) || !strings.Contains(err.Error(), want) {
				t.Fatalf("err=%v, want %q", err, want)
			}
			f.untouchedBy(t, model.AvailabilityBlocked)
		})
	}
}

// Rule: with RequireDrift an unreadable baseline is an error, never "no drift".
func TestAdoptRequireDriftWithAnUnreadableBaselineFails(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	l := f.takeLease("exec-2")
	if err := f.st.Do(t.Context(), store.UpdateState(testPK, l.Fence(), []store.Change{store.Set("baselineSha256", strings.Repeat("0", 64))})); err != nil {
		t.Fatal(err)
	}
	f.deps.PackageFunctions = func(context.Context, string) ([]observe.Target, error) {
		return []observe.Target{{Key: "api", Name: "svc-dev-api"}}, nil
	}
	in := f.input(l)
	in.RequireDrift = true
	f.db.writes.Store(0)
	if _, err := Adopt(t.Context(), f.deps, in); !errors.Is(err, ErrAdoptIncomplete) || errors.Is(err, errNoDrift) || !strings.Contains(err.Error(), "cannot be read") {
		t.Fatalf("err=%v", err)
	}
	if f.db.writes.Load() != 0 || f.nextBaselineStored() {
		t.Fatal("something was written")
	}
}

// Rule: an orphan baseline (written, close failed) is reported with its URI and the
// manual way out; no env value is in the message.
func TestAdoptOrphanBaselineMessageNamesTheObjectAndTheFix(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	if _, err := f.bl.Put(t.Context(), adoptSvc, adoptStage, adoptBaseGen+1, adoptSnap("9", "z")); err != nil {
		t.Fatal(err)
	}
	_, err := Adopt(t.Context(), f.deps, f.input(f.takeLease("exec-2")))
	if !errors.Is(err, ErrAdoptBaselineExists) {
		t.Fatalf("err=%v", err)
	}
	uri := "s3://" + adoptBucket + "/" + baseline.Key(adoptSvc, adoptStage, adoptBaseGen+1)
	for _, want := range []string{uri, "delete", "NOT referenced by STATE", "generation 3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), adoptSecret) {
		t.Fatal("env value in the message")
	}
}

// Rule: a lease that expires WHILE AWS is observed stops adopt before the baseline is
// written to S3.
func TestAdoptLeaseExpiringDuringTheObservationStopsBeforeThePut(t *testing.T) {
	t.Parallel()
	f := newAdoptFixture(t, true)
	l := f.takeLease("exec-2")
	f.aws.before = func(call int, _ *model.Snapshot) {
		if call == 2 {
			f.clock.Advance(store.LeaseDuration + time.Minute)
		}
	}
	f.db.writes.Store(0)
	if _, err := Adopt(t.Context(), f.deps, f.input(l)); !errors.Is(err, ErrAdoptLease) {
		t.Fatalf("err=%v", err)
	}
	f.untouchedBy(t, model.AvailabilityBlocked)
}
