package recover

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const takeoverRepo = "Drafteame/platform-test"

type takeoverClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *takeoverClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *takeoverClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// countingGitHub counts the questions asked to the fake GitHub.
type countingGitHub struct {
	*fakes.GitHub
	status, cancel atomic.Int64
}

func (g *countingGitHub) RunAttemptStatus(ctx context.Context, repo string, id int64, att int) (awsapi.RunStatus, error) {
	g.status.Add(1)
	return g.GitHub.RunAttemptStatus(ctx, repo, id, att)
}

func (g *countingGitHub) CancelRunAttempt(ctx context.Context, repo string, id int64, att int) error {
	g.cancel.Add(1)
	return g.GitHub.CancelRunAttempt(ctx, repo, id, att)
}

type takeoverFixture struct {
	st    *store.Store
	db    *countingDB
	clock *takeoverClock
	gh    *countingGitHub
	old   *store.Lease // exec-1 of run 4821/1, epoch 1, holder of a BLOCKED service
	in    TakeoverInput
}

// newTakeoverFixture leaves the service BLOCKED by exec-1 (run 4821/1, which
// GitHub says is in the given state), the lease expired, and OP op-X RUNNING in
// UPDATING_PUBLISHED_CONFIG with two steps.
func newTakeoverFixture(t *testing.T, run awsapi.RunStatus) *takeoverFixture {
	t.Helper()
	clock := &takeoverClock{t: time.UnixMilli(1_700_000_000_000)}
	db := &countingDB{DynamoDB: fault.NewDynamoDB(testTable)}
	st, err := store.New(db, testTable, store.WithClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	f := &takeoverFixture{st: st, db: db, clock: clock, gh: &countingGitHub{GitHub: fakes.NewGitHub()}}
	ctx := t.Context()
	if err := st.Do(ctx, store.Create(model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 3})); err != nil {
		t.Fatal(err)
	}
	oldOwner, err := store.NewOwner(4821, 1, "exec-1")
	if err != nil {
		t.Fatal(err)
	}
	if f.old, err = st.Acquire(ctx, testPK, oldOwner, 3, testOpID); err != nil {
		t.Fatal(err)
	}
	seed := []store.Write{
		store.Create(model.Op{Key: model.Key{PK: testPK, SK: model.OpSK(testOpID)}, Kind: model.OpKindDeploy, Status: model.OpRunning,
			Phase: model.PhaseUpdatingPublishedConfig, Direction: model.DirectionForward, Revision: 1, BaseGeneration: 3, ReleaseSHA: releaseSHAForTests}),
		store.Create(model.Step{Key: model.Key{PK: testPK, SK: model.StepSK(testOpID, 1)}, Kind: model.StepUpdateCode, Status: model.StepConfirmed, LeaseEpoch: 1}),
		store.Create(model.Step{Key: model.Key{PK: testPK, SK: model.StepSK(testOpID, 2)}, Kind: model.StepUpdateCode, Status: model.StepUnknown, LeaseEpoch: 1}),
	}
	if err := f.old.Transact(ctx, seed...); err != nil {
		t.Fatal(err)
	}
	if err := f.old.TransactState(ctx, []store.Change{store.Set("availability", model.AvailabilityBlocked)}, nil); err != nil {
		t.Fatal(err)
	}
	clock.Advance(store.LeaseDuration + time.Second) // the process went silent
	f.gh.SetRun(takeoverRepo, 4821, 1, run)
	newOwner, err := store.NewOwner(4822, 1, "exec-2")
	if err != nil {
		t.Fatal(err)
	}
	f.in = TakeoverInput{PK: testPK, Repo: takeoverRepo, Owner: newOwner, PollEvery: time.Second, WaitMax: 3 * time.Second,
		Sleep: func(context.Context, time.Duration) error { return nil }}
	f.db.writes.Store(0)
	return f
}

func (f *takeoverFixture) state(t *testing.T) model.State {
	t.Helper()
	s, err := f.st.GetState(t.Context(), testPK)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *takeoverFixture) requireUntouched(t *testing.T) {
	t.Helper()
	if n := f.db.writes.Load(); n != 0 {
		t.Fatalf("%d write(s) reached DynamoDB, want none", n)
	}
	s := f.state(t)
	if s.LeaseOwner != f.old.Owner || s.LeaseEpoch != f.old.Epoch || s.Availability != model.AvailabilityBlocked {
		t.Fatalf("STATE changed: %+v", s)
	}
}

// The ficha's "Listo cuando", first half: no takeover while GitHub says the run goes on.
func TestTakeoverRefusesWhileGitHubSaysTheRunIsStillRunning(t *testing.T) {
	t.Parallel()
	for _, run := range []awsapi.RunStatus{awsapi.RunInProgress, awsapi.RunQueued} {
		t.Run(string(run), func(t *testing.T) {
			t.Parallel()
			f := newTakeoverFixture(t, run)
			f.gh.SetCancelCompletes(false) // the cancel is asked for but the run does not end
			_, err := Takeover(t.Context(), f.st, f.gh, f.in)
			if !errors.Is(err, ErrRunStillActive) {
				t.Fatalf("err = %v, want ErrRunStillActive", err)
			}
			if f.gh.cancel.Load() != 1 {
				t.Fatalf("cancels = %d, want 1", f.gh.cancel.Load())
			}
			f.requireUntouched(t)
		})
	}
}

// The ficha's "Listo cuando", second half: no takeover if GitHub does not answer.
func TestTakeoverRefusesWhenGitHubDoesNotAnswer(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted) // it did end, but nobody can tell
	f.gh.SetError(errors.New("github is down"))
	_, err := Takeover(t.Context(), f.st, f.gh, f.in)
	if !errors.Is(err, ErrCannotConfirm) {
		t.Fatalf("err = %v, want ErrCannotConfirm", err)
	}
	if f.gh.cancel.Load() != 0 {
		t.Fatal("a run that GitHub could not describe must not be canceled")
	}
	f.requireUntouched(t)
}

func TestTakeoverRefusesWhenGitHubFailsWhileWaitingForTheCancel(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunInProgress)
	f.gh.SetCancelCompletes(false)
	boom := errors.New("github went down")
	f.in.Sleep = func(context.Context, time.Duration) error { f.gh.SetError(boom); return nil }
	_, err := Takeover(t.Context(), f.st, f.gh, f.in)
	if !errors.Is(err, ErrCannotConfirm) || !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	f.gh.SetError(nil)
	f.requireUntouched(t)
}

func TestTakeoverRefusesALeaseRunIDThatIsNotAGitHubRun(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"", "manual", "12", "0/1", "12/0", "a/b", "12/x"} {
		if _, _, err := ParseRunRef(ref); !errors.Is(err, ErrCannotConfirm) {
			t.Fatalf("ParseRunRef(%q) err = %v", ref, err)
		}
	}
	if id, att, err := ParseRunRef("4821/2"); err != nil || id != 4821 || att != 2 {
		t.Fatalf("ParseRunRef = %d %d %v", id, att, err)
	}
}

func TestTakeoverRefusesALiveLeaseWithoutAskingGitHub(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunInProgress)
	f.clock.Advance(-store.LeaseDuration) // the lease is alive again
	_, err := Takeover(t.Context(), f.st, f.gh, f.in)
	if !errors.Is(err, ErrLeaseNotExpired) {
		t.Fatalf("err = %v, want ErrLeaseNotExpired", err)
	}
	if f.gh.status.Load() != 0 || f.gh.cancel.Load() != 0 {
		t.Fatal("a live process must never be asked about or canceled")
	}
	f.requireUntouched(t)
}

func TestTakeoverWithAFreeServiceHasNothingToTakeOver(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	if err := f.old.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.db.writes.Store(0)
	_, err := Takeover(t.Context(), f.st, f.gh, f.in)
	if !errors.Is(err, ErrNothingToTakeOver) {
		t.Fatalf("err = %v", err)
	}
	if f.db.writes.Load() != 0 {
		t.Fatal("wrote something")
	}
}

func TestTakeoverInputIsValidated(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	for name, mut := range map[string]func(*TakeoverInput){
		"pk":    func(in *TakeoverInput) { in.PK = " " },
		"repo":  func(in *TakeoverInput) { in.Repo = "" },
		"owner": func(in *TakeoverInput) { in.Owner = store.Owner{} },
	} {
		in := f.in
		mut(&in)
		if _, err := Takeover(t.Context(), f.st, f.gh, in); !errors.Is(err, ErrTakeoverInput) || !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if f.db.writes.Load() != 0 || f.gh.status.Load() != 0 {
		t.Fatal("invalid input reached DynamoDB or GitHub")
	}
}

func TestTakeoverRefusesAFinalOperation(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	op, err := f.st.GetOp(t.Context(), testPK, testOpID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.Do(t.Context(), store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, op.Revision,
		[]store.Change{store.Set("status", model.OpSucceeded)})); err != nil {
		t.Fatal(err)
	}
	if _, err := Takeover(t.Context(), f.st, f.gh, f.in); !errors.Is(err, ErrNotTakeable) {
		t.Fatalf("err = %v", err)
	}
}

func TestTakeoverTakesTheTurnOnceGitHubConfirmsTheRunEnded(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	res, err := Takeover(t.Context(), f.st, f.gh, f.in)
	if err != nil {
		t.Fatal(err)
	}
	if f.gh.cancel.Load() != 0 || res.Canceled || res.Replayed {
		t.Fatalf("a run that already ended is not canceled: %+v", res)
	}
	now := f.clock.Now().UnixMilli()
	s := f.state(t)
	if s.LeaseOwner != f.in.Owner.Name || s.LeaseEpoch != 2 || s.LeaseRunID != "4822/1" || s.LeaseExpiresAt != now+store.LeaseDuration.Milliseconds() {
		t.Fatalf("STATE lease = %+v", s)
	}
	// The service stays as it was: still BLOCKED, still this op, same generation.
	if s.Availability != model.AvailabilityBlocked || s.ActiveOperationID != testOpID || s.Generation != 3 {
		t.Fatalf("STATE availability/op/generation changed: %+v", s)
	}
	if res.Lease == nil || res.Lease.Epoch != 2 || res.PreviousOwner != f.old.Owner || res.PreviousRunID != "4821/1" || res.OpID != testOpID || res.StepSeq != 3 {
		t.Fatalf("result = %+v", res)
	}
	step, err := f.st.GetStep(t.Context(), testPK, testOpID, 3)
	if err != nil {
		t.Fatal(err)
	}
	if step.Kind != model.StepTakeover || step.Status != model.StepConfirmed || step.PreviousOwner != f.old.Owner ||
		step.ConfirmedBy != "run 4821/1 completed" || step.ExecutionID != "exec-2" || step.LeaseEpoch != 2 {
		t.Fatalf("TAKEOVER step = %+v", step)
	}
	op, err := f.st.GetOp(t.Context(), testPK, testOpID)
	if err != nil {
		t.Fatal(err)
	}
	if op.Phase != model.PhaseReconciling || op.Status != model.OpRunning || op.Revision != 2 {
		t.Fatalf("OP = %+v", op)
	}
	// The earlier steps are not touched ("an annotated step is never modified").
	if s2, _ := f.st.GetStep(t.Context(), testPK, testOpID, 2); s2.Status != model.StepUnknown {
		t.Fatalf("step 2 = %+v", s2)
	}
	// The new lease writes; the new holder is the one fenced in.
	if err := res.Lease.Guard(); err != nil {
		t.Fatalf("new lease: %v", err)
	}
}

// Fencing (SPEC #caos CH-01.6): the process that was replaced cannot keep writing.
func TestTakeoverFencesTheReplacedProcess(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	if _, err := Takeover(t.Context(), f.st, f.gh, f.in); err != nil {
		t.Fatal(err)
	}
	zombie := store.Create(model.Step{Key: model.Key{PK: testPK, SK: model.StepSK(testOpID, 9)}, Kind: model.StepUpdateCode, Status: model.StepIntent, LeaseEpoch: 1})
	if err := f.old.Transact(t.Context(), zombie); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("zombie write err = %v, want ErrLeaseLost", err)
	}
	if err := f.old.Renew(t.Context()); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("zombie renew err = %v, want ErrLeaseLost", err)
	}
	if _, err := f.st.GetStep(t.Context(), testPK, testOpID, 9); err == nil {
		t.Fatal("the zombie's step was written")
	}
}

func TestTakeoverCancelsARunningRunAndWaitsForIt(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunInProgress) // by default the fake's cancel completes the run
	var slept int
	f.in.Sleep = func(context.Context, time.Duration) error { slept++; return nil }
	res, err := Takeover(t.Context(), f.st, f.gh, f.in)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Canceled || f.gh.cancel.Load() != 1 || slept != 1 {
		t.Fatalf("canceled=%v cancels=%d slept=%d", res.Canceled, f.gh.cancel.Load(), slept)
	}
	if st, _ := f.gh.RunAttemptStatus(t.Context(), takeoverRepo, 4821, 1); st != awsapi.RunCompleted {
		t.Fatalf("run = %s", st)
	}
	if s := f.state(t); s.LeaseEpoch != 2 || s.LeaseOwner != f.in.Owner.Name {
		t.Fatalf("STATE = %+v", s)
	}
}

func TestTakeoverWaitForTheCancelStopsWithTheContext(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunInProgress)
	f.gh.SetCancelCompletes(false)
	f.in.Sleep = nil // the real wait, which must respect ctx
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Takeover(ctx, f.st, f.gh, f.in)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	f.requireUntouched(t)
}

// Replay: an attempt whose answer was lost already took the turn; asking again
// returns the same lease and writes nothing (S2 TakeOver).
func TestTakeoverReplayReturnsTheSameLeaseWithoutWriting(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	first, err := Takeover(t.Context(), f.st, f.gh, f.in)
	if err != nil {
		t.Fatal(err)
	}
	f.db.writes.Store(0)
	status := f.gh.status.Load()
	again, err := Takeover(t.Context(), f.st, f.gh, f.in)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replayed || again.Lease.Epoch != first.Lease.Epoch || f.db.writes.Load() != 0 || f.gh.status.Load() != status {
		t.Fatalf("replay = %+v writes=%d", again, f.db.writes.Load())
	}
}

// CH-04.3: two takeovers that read the same turn, only one gets in.
func TestTakeoverTwoAtOnceOnlyOneWins(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	second, err := store.NewOwner(4823, 1, "exec-3")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, o := range []store.Owner{f.in.Owner, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in := f.in
			in.Owner = o
			_, errs[i] = Takeover(t.Context(), f.st, f.gh, in)
		}()
	}
	wg.Wait()
	wins := 0
	for _, e := range errs {
		switch {
		case e == nil:
			wins++
		case errors.Is(e, ErrTakeoverConflict), errors.Is(e, ErrLeaseNotExpired):
		default:
			t.Fatalf("unexpected error: %v", e)
		}
	}
	if wins != 1 {
		t.Fatalf("%d takeovers won, want exactly 1 (%v)", wins, errs)
	}
	if s := f.state(t); s.LeaseEpoch != 2 {
		t.Fatalf("epoch = %d, want 2", s.LeaseEpoch)
	}
	if steps, _ := f.st.ListSteps(t.Context(), testPK, testOpID); len(steps) != 3 {
		t.Fatalf("%d steps, want 3 (one TAKEOVER)", len(steps))
	}
}

// CH-04.4: the old process renews right after the read; the takeover loses and writes nothing.
func TestTakeoverLosesToARenewalThatGotInFirst(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	h := &hookStore{Store: f.st}
	h.afterGetState = func() {
		h.afterGetState = nil
		if err := f.old.Renew(t.Context()); err != nil {
			t.Errorf("renew: %v", err)
		}
	}
	_, err := Takeover(t.Context(), h, f.gh, f.in)
	if !errors.Is(err, ErrTakeoverConflict) {
		t.Fatalf("err = %v, want ErrTakeoverConflict", err)
	}
	if s := f.state(t); s.LeaseOwner != f.old.Owner || s.LeaseEpoch != 1 {
		t.Fatalf("STATE = %+v", s)
	}
	if steps, _ := f.st.ListSteps(t.Context(), testPK, testOpID); len(steps) != 2 {
		t.Fatalf("%d steps, want 2: nothing is written", len(steps))
	}
	if op, _ := f.st.GetOp(t.Context(), testPK, testOpID); op.Phase != model.PhaseUpdatingPublishedConfig {
		t.Fatalf("OP changed: %+v", op)
	}
}

func TestTakeoverLosesIfTheOpChangedAfterTheRead(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	h := &hookStore{Store: f.st}
	h.afterGetOp = func() {
		h.afterGetOp = nil
		op, _ := f.st.GetOp(t.Context(), testPK, testOpID)
		if err := f.old.Transact(t.Context(), store.UpdateRow(model.Key{PK: testPK, SK: model.OpSK(testOpID)}, op.Revision,
			[]store.Change{store.Set("phase", model.PhaseRollingOut)})); err != nil {
			t.Errorf("op update: %v", err)
		}
	}
	if _, err := Takeover(t.Context(), h, f.gh, f.in); !errors.Is(err, ErrTakeoverConflict) {
		t.Fatalf("err = %v", err)
	}
	if s := f.state(t); s.LeaseEpoch != 1 {
		t.Fatalf("epoch = %d: the takeover must be atomic with the OP update", s.LeaseEpoch)
	}
}

// Rule 3 (stale read): a decision made on an old STATE is stopped by the condition.
func TestTakeoverStaleStateReadIsStoppedByTheCondition(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	stale := f.state(t)
	other, err := store.NewOwner(4824, 1, "exec-4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.TakeOver(t.Context(), testPK, other); err != nil { // someone else took over
		t.Fatal(err)
	}
	h := &staleStore{Store: f.st, state: stale}
	if _, err := Takeover(t.Context(), h, f.gh, f.in); !errors.Is(err, ErrTakeoverConflict) {
		t.Fatalf("err = %v", err)
	}
	if s := f.state(t); s.LeaseOwner != other.Name {
		t.Fatalf("STATE = %+v", s)
	}
}

type staleStore struct {
	*store.Store
	state model.State
}

func (s *staleStore) GetState(context.Context, string) (model.State, error) { return s.state, nil }

// Takeover must never end up asking GitHub to cancel the run it is running in.
func TestTakeoverRefusesALeaseOfItsOwnRunAttempt(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunInProgress)
	same, err := store.NewOwner(4821, 1, "exec-9") // same run and attempt as the lease holder
	if err != nil {
		t.Fatal(err)
	}
	f.in.Owner = same
	if _, err := Takeover(t.Context(), f.st, f.gh, f.in); !errors.Is(err, ErrTakeoverOwnRun) {
		t.Fatalf("err = %v", err)
	}
	if f.gh.status.Load() != 0 || f.gh.cancel.Load() != 0 {
		t.Fatal("GitHub was asked about the run of this very process")
	}
	f.requireUntouched(t)
}

// cancelFailingGitHub refuses every cancel (GitHub answers 409 for a run that
// has just ended or cannot be canceled); ends makes the run complete meanwhile.
type cancelFailingGitHub struct {
	*countingGitHub
	ends bool
}

func (g *cancelFailingGitHub) CancelRunAttempt(ctx context.Context, repo string, id int64, att int) error {
	g.cancel.Add(1)
	if g.ends {
		g.SetRun(repo, id, att, awsapi.RunCompleted)
	}
	return &HTTPError{Op: "cancel run", Status: 409}
}

func TestTakeoverCancelRefusedButRunEndedIsOK(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunInProgress)
	gh := &cancelFailingGitHub{countingGitHub: f.gh, ends: true}
	res, err := Takeover(t.Context(), f.st, gh, f.in)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Canceled || f.state(t).LeaseEpoch != 2 {
		t.Fatalf("res = %+v", res)
	}
}

func TestTakeoverCancelRefusedWhileRunStillActiveTakesNothing(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunInProgress)
	gh := &cancelFailingGitHub{countingGitHub: f.gh}
	_, err := Takeover(t.Context(), f.st, gh, f.in)
	if !errors.Is(err, ErrCannotConfirm) || errors.Is(err, ErrRunStillActive) {
		t.Fatalf("err = %v, want ErrCannotConfirm", err)
	}
	f.requireUntouched(t)
}

// slowGitHub answers the first status and then blocks until ctx ends, like a
// GitHub that takes long on every call.
type slowGitHub struct {
	*countingGitHub
	calls atomic.Int64
}

func (g *slowGitHub) RunAttemptStatus(ctx context.Context, repo string, id int64, att int) (awsapi.RunStatus, error) {
	if g.calls.Add(1) == 1 {
		return awsapi.RunInProgress, nil
	}
	<-ctx.Done()
	return "", ctx.Err()
}

// WaitMax is real time: a slow GitHub cannot stretch it past the bound.
func TestTakeoverWaitIsBoundedInRealTime(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunInProgress)
	f.gh.SetCancelCompletes(false)
	f.in.WaitMax = 20 * time.Millisecond
	f.in.PollEvery = time.Millisecond
	gh := &slowGitHub{countingGitHub: f.gh}
	start := time.Now()
	_, err := Takeover(t.Context(), f.st, gh, f.in)
	if !errors.Is(err, ErrRunStillActive) {
		t.Fatalf("err = %v, want ErrRunStillActive", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
	f.requireUntouched(t)
}

func TestValidRepo(t *testing.T) {
	t.Parallel()
	for repo, want := range map[string]bool{
		"Drafteame/platform-test": true, "a/b": true, "o/r.go_x-1": true,
		"": false, "a": false, "a/b/c": false, "/b": false, "a/": false, "../b": false, "a/..": false, "./b": false,
		"a/b?x=1": false, "a/b#": false, "a b/c": false, "a/b%2f": false, "a/../b": false,
	} {
		if ValidRepo(repo) != want {
			t.Fatalf("ValidRepo(%q) = %v", repo, !want)
		}
	}
}
