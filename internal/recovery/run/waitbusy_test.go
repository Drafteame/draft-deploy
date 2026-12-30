package run

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

type scriptedState struct {
	reads []model.State // consumed in order; the last one repeats
	err   error
	i     int
}

func (s *scriptedState) GetState(context.Context, string) (model.State, error) {
	if s.err != nil {
		return model.State{}, s.err
	}
	st := s.reads[min(s.i, len(s.reads)-1)]
	s.i++
	return st, nil
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }
func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.now = c.now.Add(d)
	return nil
}

func busyState(c *fakeClock, leaseIn time.Duration) model.State {
	return model.State{Availability: model.AvailabilityBusy, ActiveOperationID: "op-a", LeaseOwner: "77/1/e1", LeaseRunID: "77/1", LeaseExpiresAt: c.now.Add(leaseIn).UnixMilli()}
}

// opScripted is a scriptedState that can also read the operation row, as the store does.
type opScripted struct {
	scriptedState
	sha string
}

func (s *opScripted) GetOp(context.Context, string, string) (model.Op, error) {
	return model.Op{ReleaseSHA: s.sha}, nil
}

// An operation left open by a run that stopped at a clean cut (YieldWrite): BUSY, the operation still there, no leaseOwner.
// The deploy must fail at once, name the stopped run and its commit, and not wait for the cap.
func TestWaitIdleFailsAtOnceForAnInterruptedOperationWithoutLease(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_000_000, 0)}
	yielded := model.State{Availability: model.AvailabilityBusy, ActiveOperationID: "op-a", YieldedRunID: "52528618364/1"}
	st := &opScripted{scriptedState: scriptedState{reads: []model.State{yielded}}, sha: "ca9b9f0a4bed353aa796bbffe2ff7f69df99fa38"}
	waited, err := WaitIdle(t.Context(), st, "pk", WaitOptions{Cap: 15 * time.Minute, Poll: 15 * time.Second, Now: c.Now, Sleep: c.Sleep})
	var busy *BusyError
	if !errors.As(err, &busy) || !busy.Interrupted {
		t.Fatalf("err = %v, want an interrupted BusyError", err)
	}
	if waited != 0 || !c.now.Equal(time.Unix(1_000_000, 0)) {
		t.Errorf("waited %s and the clock moved to %s: it must not wait", waited, c.now)
	}
	if busy.OpID != "op-a" || busy.RunID != "52528618364/1" || busy.Commit != "ca9b9f0a4bed353aa796bbffe2ff7f69df99fa38" {
		t.Errorf("busy error names op %q, run %q, commit %q", busy.OpID, busy.RunID, busy.Commit)
	}
}

// A just-created operation has its lease in the same write that made it BUSY: it has an owner and a future expiry, so it
// is alive and the wait keeps going until the cap, as before.
func TestWaitIdleDoesNotTreatAJustCreatedOperationAsDead(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_000_000, 0)}
	fresh := busyState(c, time.Hour) // owner and a lease that outlives the cap
	waited, err := WaitIdle(t.Context(), &scriptedState{reads: []model.State{fresh}}, "pk", WaitOptions{
		Cap: 15 * time.Minute, Poll: 15 * time.Second, Now: c.Now, Sleep: c.Sleep,
	})
	var busy *BusyError
	if !errors.As(err, &busy) || busy.Interrupted || busy.LeaseExpired {
		t.Fatalf("err = %v, want a plain BusyError at the cap", err)
	}
	if waited != 15*time.Minute {
		t.Errorf("waited %s, want the whole cap", waited)
	}
}

func TestWaitIdleWaitsUntilTheServiceIsFreeAndNotifiesEveryMinute(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_000_000, 0)}
	busy := busyState(c, time.Hour) // the holder keeps renewing: far lease
	reads := []model.State{busy, busy, busy, busy, busy, busy, busy, busy, busy, busy, busy, busy, busy, busy, busy, busy, {Availability: model.AvailabilityAvailable}}
	var notices []outcome.Facts
	var ticks []time.Duration
	waited, err := WaitIdle(t.Context(), &scriptedState{reads: reads}, "pk", WaitOptions{
		Cap: 15 * time.Minute, Poll: 15 * time.Second, Now: c.Now, Sleep: c.Sleep, Notify: func(f outcome.Facts) { notices = append(notices, f) },
		Tick: func(waited, limit time.Duration, op string) {
			if limit != 15*time.Minute || op != "op-a" {
				t.Errorf("tick with cap %s and holder %q", limit, op)
			}
			ticks = append(ticks, waited)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if waited != 4*time.Minute {
		t.Fatalf("waited %s, want 4m (16 polls of 15 s)", waited)
	}
	// One tick per poll (15 s), so the deploy log says what it waits for between two notices of a minute.
	if len(ticks) != 16 || ticks[1] != 15*time.Second {
		t.Fatalf("ticks %v, want one per 15 s poll", ticks)
	}
	if len(notices) != 4 || notices[0].HolderOp != "op-a" || notices[0].HolderRun != "77/1" || notices[0].LeaseExpiresAt.IsZero() {
		t.Fatalf("notices = %+v, want one per minute naming the operation, the run and the lease", notices)
	}
}

func TestWaitIdleGivesUpAtTheCapWithABusyError(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_000_000, 0)}
	waited, err := WaitIdle(t.Context(), &scriptedState{reads: []model.State{busyState(c, 24*time.Hour)}}, "pk",
		WaitOptions{Cap: 2 * time.Minute, Poll: 30 * time.Second, Now: c.Now, Sleep: c.Sleep})
	var busy *BusyError
	if !errors.As(err, &busy) || !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want a BusyError", err)
	}
	if busy.LeaseExpired || busy.Waited < 2*time.Minute || waited < 2*time.Minute || busy.OpID != "op-a" {
		t.Fatalf("busy = %+v waited %s", busy, waited)
	}
	if rep := reportOfError(err, nil, ""); rep.ExitCode != ExitBusy || rep.Result != "BUSY" {
		t.Fatalf("report = %+v, want BUSY exit 5", rep)
	}
}

// A holder that died leaves the operation open: its lease runs out and the state stays BUSY. Waiting cannot free it, so the wait
// ends at once and says so; it never takes over.
func TestWaitIdleStopsWhenTheLeaseOfTheHolderRanOut(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_000_000, 0)}
	dead := busyState(c, -10*time.Minute)
	_, err := WaitIdle(t.Context(), &scriptedState{reads: []model.State{dead}}, "pk", WaitOptions{Cap: time.Hour, Now: c.Now, Sleep: c.Sleep})
	var busy *BusyError
	if !errors.As(err, &busy) || !busy.LeaseExpired {
		t.Fatalf("err = %v, want a BusyError with LeaseExpired", err)
	}
	if c.now != time.Unix(1_000_000, 0) {
		t.Fatalf("the wait slept %s for a holder that is gone", c.now.Sub(time.Unix(1_000_000, 0)))
	}
	o := BuildOutcome(err, reportOfError(err, nil, ""), "svc", "dev", outcome.Env{})
	if o.ID != outcome.Busy || !strings.Contains(o.Why, "still open") || !strings.Contains(o.Action, "resume") {
		t.Fatalf("outcome = %+v: it must say the operation is open and name resume/takeover, with no promise of an automatic takeover", o)
	}
}

func TestWaitIdleDoesNotWaitForBlockedOrNewServices(t *testing.T) {
	for name, st := range map[string]*scriptedState{
		"blocked":   {reads: []model.State{{Availability: model.AvailabilityBlocked}}},
		"available": {reads: []model.State{{Availability: model.AvailabilityAvailable}}},
		"new":       {err: store.ErrNotFound},
	} {
		c := &fakeClock{now: time.Unix(1_000_000, 0)}
		if waited, err := WaitIdle(t.Context(), st, "pk", WaitOptions{Now: c.Now, Sleep: c.Sleep}); err != nil || waited != 0 {
			t.Errorf("%s: waited %s err %v, want no wait", name, waited, err)
		}
	}
}

func TestWaitBusyFromEnv(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 0, "false": 0, "true": DefaultWaitBusy, "10m": 10 * time.Minute} {
		got, err := WaitBusyFromEnv(func(string) string { return in })
		if err != nil || got != want {
			t.Errorf("%q: %s %v, want %s", in, got, err, want)
		}
	}
	if _, err := WaitBusyFromEnv(func(string) string { return "soon" }); err == nil {
		t.Error("a value that is not a duration must be refused")
	}
}
