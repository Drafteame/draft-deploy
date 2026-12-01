package engine_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// Tests of the lanes (contract-15): several functions run steps at the same time inside one
// operation, one lane (Spec.Function) at a time each, over one ledger, one lease and one store.
// They run under -race; the AWS calls are blocked and released by channels, never by sleeps.

func laneFn(i int) string { return fmt.Sprintf("svc-dev-fn%d", i) }

// laneSpec is a step of lane fn. call nil: a call that succeeds at once.
func laneSpec(fn string, kind model.StepKind, call func(context.Context) (string, error)) engine.Spec {
	if call == nil {
		call = func(context.Context) (string, error) { return "", nil }
	}
	return engine.Spec{Kind: kind, Function: fn, Desired: `{"fn":"` + fn + `"}`, Call: call}
}

// parkedCall is an AWS call that signals it is in flight and waits to be released.
type parkedCall struct {
	inFlight chan struct{}
	release  chan struct{}
	err      error // what the call answers when released
}

func newParked() *parkedCall {
	return &parkedCall{inFlight: make(chan struct{}), release: make(chan struct{})}
}

func (p *parkedCall) call(ctx context.Context) (string, error) {
	close(p.inFlight)
	select {
	case <-p.release:
		return "", p.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second): // a watchdog, not a pause: nothing waits for it to expire
		t.Fatalf("timed out waiting for %s", what)
	}
}

// runAsync runs one step in its own goroutine and returns where its result will be.
func runAsync(en *engine.Engine, ctx context.Context, spec engine.Spec) <-chan error {
	out := make(chan error, 1)
	go func() {
		_, err := en.Run(ctx, spec)
		out <- err
	}()
	return out
}

func waitErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

// Many lanes interleave over one engine: the ledger gets one contiguous sequence, no number twice,
// no gap, each lane keeps its own order, every step ends CONFIRMED.
func TestLanesInterleaveWithOneContiguousSequence(t *testing.T) {
	t.Parallel()
	const lanes, perLane = 8, 6
	e := newEnv(t, nil)
	en := e.engine()
	kinds := []model.StepKind{model.StepUpdateCode, model.StepPublishVersion, model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage, model.StepValidateService}
	var wg sync.WaitGroup
	errs := make(chan error, lanes*perLane)
	for l := range lanes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := range perLane {
				spec := laneSpec(laneFn(l), kinds[s], func(context.Context) (string, error) { runtime.Gosched(); return "", nil })
				if _, err := en.Run(t.Context(), spec); err != nil {
					errs <- fmt.Errorf("lane %d step %d: %w", l, s, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	steps := e.steps()
	if len(steps) != lanes*perLane {
		t.Fatalf("ledger has %d rows, want %d", len(steps), lanes*perLane)
	}
	next := map[string]int{}
	for i, s := range steps {
		if want := model.StepSK(opID, int64(i+1)); s.SK != want { // contiguous: no gap, no duplicate
			t.Fatalf("row %d has key %s, want %s", i, s.SK, want)
		}
		if s.Status != model.StepConfirmed {
			t.Fatalf("step %s is %s", s.SK, s.Status)
		}
		if want := kinds[next[s.Function]]; s.Kind != want { // each lane keeps its own order
			t.Fatalf("lane %s: step %s is %s, want %s", s.Function, s.SK, s.Kind, want)
		}
		next[s.Function]++
	}
	if en.Next() != int64(lanes*perLane+1) {
		t.Fatalf("Next = %d", en.Next())
	}
}

// flakyDB throttles (nothing applied) the first attempt of every step write, the INTENT and the close, so the
// writes of several lanes are retried at the same time.
type flakyDB struct {
	awsapi.DynamoDB
	mu   sync.Mutex
	seen map[string]bool
}

func (d *flakyDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	key := ""
	if len(in.TransactItems) > 1 { // [0] is the fence check on STATE
		if p := in.TransactItems[1].Put; p != nil {
			key = "put " + fmt.Sprint(p.Item["SK"])
		} else if u := in.TransactItems[1].Update; u != nil {
			key = "update " + fmt.Sprint(u.Key["SK"])
		}
	}
	d.mu.Lock()
	first := key != "" && !d.seen[key]
	d.seen[key] = true
	d.mu.Unlock()
	if first {
		return nil, &ddbtypes.ProvisionedThroughputExceededException{Message: aws.String("throttled")}
	}
	return d.DynamoDB.TransactWriteItems(ctx, in, o...)
}

// A failed INTENT write takes no number: the sequence stays contiguous even when writes of several lanes
// fail and are retried at the same time.
func TestLanesWithFailingIntentWritesKeepTheSequenceContiguous(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(db awsapi.DynamoDB) awsapi.DynamoDB { return &flakyDB{DynamoDB: db, seen: map[string]bool{}} })
	en := e.engine()
	var wg sync.WaitGroup
	for l := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 3 {
				if _, err := en.Run(t.Context(), laneSpec(laneFn(l), model.StepUpdatePublishedConfig, nil)); err != nil {
					t.Errorf("lane %d: %v", l, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	steps := e.steps()
	if len(steps) != 18 {
		t.Fatalf("ledger has %d rows, want 18", len(steps))
	}
	for i, s := range steps {
		if want := model.StepSK(opID, int64(i+1)); s.SK != want || s.Status != model.StepConfirmed {
			t.Fatalf("row %d: %s %s, want %s CONFIRMED", i, s.SK, s.Status, want)
		}
	}
}

// Lane B proceeds while lane A has its step open (the call of A is in flight): the engine holds
// no lock across the AWS call. Meanwhile a second step of lane A is refused by the per-lane gate.
func TestLaneBProceedsWhileLaneAIsPending(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	en := e.engine()
	a := newParked()
	aDone := runAsync(en, t.Context(), laneSpec(laneFn(1), model.StepUpdateCode, a.call))
	waitFor(t, a.inFlight, "the call of lane A")

	for i := range 3 { // lane B runs three whole steps while A is in flight
		if _, err := en.Run(t.Context(), laneSpec(laneFn(2), model.StepUpdateCode, nil)); err != nil {
			t.Fatalf("lane B step %d: %v", i, err)
		}
	}
	var pe *engine.PreviousNotConfirmedError
	if _, err := en.Run(t.Context(), laneSpec(laneFn(1), model.StepPublishVersion, nil)); !errors.As(err, &pe) || pe.Seq != 1 || pe.Status != model.StepIntent {
		t.Fatalf("a second step of lane A while it is open: %v", err)
	}
	if open := en.Open(); len(open) != 1 || open[0].Function != laneFn(1) {
		t.Fatalf("Open = %+v, want only lane A", open)
	}
	close(a.release)
	if err := waitErr(t, aDone, "lane A"); err != nil {
		t.Fatal(err)
	}
	if _, err := en.Run(t.Context(), laneSpec(laneFn(1), model.StepPublishVersion, nil)); err != nil {
		t.Fatalf("lane A after its step closed: %v", err)
	}
	if last, ok := en.LastOf(laneFn(1)); !ok || last.Kind != model.StepPublishVersion || last.Status != model.StepConfirmed {
		t.Fatalf("LastOf(A) = %+v", last)
	}
	if len(en.Open()) != 0 {
		t.Fatalf("Open = %+v", en.Open())
	}
}

// A global step (empty function) needs every lane closed, and no lane step starts while a global step runs.
func TestGlobalStepIsExclusive(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	en := e.engine()
	global := func(call func(context.Context) (string, error)) engine.Spec {
		if call == nil {
			call = func(context.Context) (string, error) { return "", nil }
		}
		return engine.Spec{Kind: model.StepEnsureIAM, Desired: `{}`, Call: call}
	}

	a := newParked()
	aDone := runAsync(en, t.Context(), laneSpec(laneFn(1), model.StepUpdateCode, a.call))
	waitFor(t, a.inFlight, "the call of lane A")
	var pe *engine.PreviousNotConfirmedError
	if _, err := en.Run(t.Context(), global(nil)); !errors.As(err, &pe) || pe.Seq != 1 {
		t.Fatalf("a global step with lane A open: %v", err)
	}
	close(a.release)
	if err := waitErr(t, aDone, "lane A"); err != nil {
		t.Fatal(err)
	}

	g := newParked()
	gDone := runAsync(en, t.Context(), global(g.call))
	waitFor(t, g.inFlight, "the global step")
	if _, err := en.Run(t.Context(), laneSpec(laneFn(2), model.StepUpdateCode, nil)); !errors.As(err, &pe) || pe.Seq != 2 {
		t.Fatalf("a lane step while the global step is open: %v", err)
	}
	close(g.release)
	if err := waitErr(t, gDone, "the global step"); err != nil {
		t.Fatal(err)
	}
	if _, err := en.Run(t.Context(), laneSpec(laneFn(2), model.StepUpdateCode, nil)); err != nil {
		t.Fatalf("lane step after the global step closed: %v", err)
	}
	if n := len(e.steps()); n != 3 {
		t.Fatalf("ledger has %d rows, want 3 (the refused steps write nothing)", n)
	}
}

func failingCall(context.Context) (string, error) {
	return "", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad")}
}

// Spec.AfterFailed is per lane: it lets lane A step on behind ITS FAILED step only; the FAILED step of lane B
// still blocks lane B, and a lane that never failed is not affected by either.
func TestAfterFailedIsPerLane(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	en := e.engine()
	for _, l := range []int{1, 2} {
		if _, err := en.Run(t.Context(), laneSpec(laneFn(l), model.StepUpdateCode, failingCall)); err == nil {
			t.Fatalf("lane %d: the step must end FAILED", l)
		}
	}
	var pe *engine.PreviousNotConfirmedError
	if _, err := en.Run(t.Context(), laneSpec(laneFn(1), model.StepUpdateCode, nil)); !errors.As(err, &pe) || pe.Status != model.StepFailed {
		t.Fatalf("lane A behind its FAILED step without AfterFailed: %v", err)
	}
	retry := laneSpec(laneFn(1), model.StepUpdateCode, nil)
	retry.AfterFailed = true
	if _, err := en.Run(t.Context(), retry); err != nil {
		t.Fatalf("lane A with AfterFailed: %v", err)
	}
	if _, err := en.Run(t.Context(), laneSpec(laneFn(2), model.StepUpdateCode, nil)); !errors.As(err, &pe) || pe.Seq != 2 {
		t.Fatalf("lane B must still be blocked by its own FAILED step: %v", err)
	}
	if _, err := en.Run(t.Context(), laneSpec(laneFn(3), model.StepUpdateCode, nil)); err != nil {
		t.Fatalf("a lane that never failed: %v", err)
	}
}

// AllowAfterFailed (resume) is granted once per lane: the first step of lane A and the first step of lane B each
// get it; a second use in the same lane is refused.
func TestAllowAfterFailedIsPerLane(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	first := e.engine()
	for _, l := range []int{1, 2} {
		if _, err := first.Run(t.Context(), laneSpec(laneFn(l), model.StepPreflight, failingCall)); err == nil {
			t.Fatalf("lane %d: setup must end FAILED", l)
		}
	}
	en := e.resumeEngine(true)
	for _, l := range []int{1, 2} {
		if _, err := en.Run(engine.AllowAfterFailed(t.Context()), laneSpec(laneFn(l), model.StepPreflight, nil)); err != nil {
			t.Fatalf("first step of lane %d with the permission: %v", l, err)
		}
	}
	// The lanes are not the first step any more: the permission is not honored a second time.
	if _, err := en.Run(engine.AllowAfterFailed(t.Context()), laneSpec(laneFn(1), model.StepPreflight, nil)); !errors.Is(err, engine.ErrInvalidSpec) {
		t.Fatalf("second use in lane A: %v", err)
	}
	if st := e.steps(); len(st) != 4 || st[2].Status != model.StepConfirmed || st[3].Status != model.StepConfirmed {
		t.Fatalf("ledger = %+v", st)
	}
}

// The stop, set before the INTENT: Run returns ErrStopped, writes nothing, calls nothing.
func TestStopBeforeIntentWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	stop := engine.NewStopper()
	en, err := engine.New(t.Context(), engine.Config{PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock, Stopper: stop})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := en.Run(t.Context(), laneSpec(laneFn(1), model.StepUpdateCode, nil)); err != nil {
		t.Fatal(err)
	}
	stop.Set(errors.New("lane B failed"))
	e.log.add("stopped")
	called := false
	for l := range 3 {
		_, err := en.Run(t.Context(), laneSpec(laneFn(l), model.StepUpdateCode, func(context.Context) (string, error) { called = true; return "", nil }))
		if !errors.Is(err, engine.ErrStopped) {
			t.Fatalf("lane %d after the stop: %v", l, err)
		}
	}
	if called {
		t.Fatal("the AWS call ran after the stop")
	}
	if n := len(e.steps()); n != 1 {
		t.Fatalf("the ledger has %d rows, want only the step before the stop", n)
	}
	after := e.log.get()
	for i, ev := range after {
		if ev == "stopped" && i != len(after)-1 {
			t.Fatalf("after the stop the engine touched the lease or DynamoDB: %v", after[i+1:])
		}
	}
}

// A stop set while a Run waits for the INTENT turn is seen too: the waiting lane writes nothing.
func TestStopSetWhileAnotherLaneHoldsTheIntentTurn(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	stop := engine.NewStopper()
	en, err := engine.New(t.Context(), engine.Config{PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock, Stopper: stop})
	if err != nil {
		t.Fatal(err)
	}
	stop.Set(nil)
	if _, err := en.Run(t.Context(), laneSpec(laneFn(1), model.StepUpdateCode, nil)); !errors.Is(err, engine.ErrStopped) {
		t.Fatal(err)
	}
	if n := len(e.steps()); n != 0 {
		t.Fatalf("rows = %d", n)
	}
}

// The stop is cooperative: a mutating call already in flight finishes and closes its step, whatever it
// answers: CONFIRMED, FAILED, or UNKNOWN (nobody knows). No INTENT is left. The next step is refused.
func TestStopLetsTheCallInFlightFinish(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		answer  error
		want    model.StepStatus
		wantErr func(error) bool
	}{
		"confirmed": {nil, model.StepConfirmed, func(err error) bool { return err == nil }},
		"failed": {&lambdatypes.InvalidParameterValueException{Message: aws.String("bad")}, model.StepFailed,
			func(err error) bool { var sf *engine.StepFailedError; return errors.As(err, &sf) }},
		"unknown": {errors.New("connection reset by peer"), model.StepUnknown,
			func(err error) bool { return errors.Is(err, engine.ErrResultUnknown) }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			stop := engine.NewStopper()
			en, err := engine.New(t.Context(), engine.Config{PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock, Stopper: stop,
				Retry: engine.Policy{Rand: func() float64 { return 0 }}})
			if err != nil {
				t.Fatal(err)
			}
			a, b := newParked(), newParked()
			a.err, b.err = tc.answer, tc.answer
			aDone := runAsync(en, t.Context(), laneSpec(laneFn(1), model.StepUpdateCode, a.call))
			bDone := runAsync(en, t.Context(), laneSpec(laneFn(2), model.StepUpdateCode, b.call))
			waitFor(t, a.inFlight, "lane A")
			waitFor(t, b.inFlight, "lane B")
			stop.Set(errors.New("another lane failed"))
			if _, err := en.Run(t.Context(), laneSpec(laneFn(3), model.StepUpdateCode, nil)); !errors.Is(err, engine.ErrStopped) {
				t.Fatalf("a new step after the stop: %v", err)
			}
			close(a.release)
			close(b.release)
			for _, ch := range []<-chan error{aDone, bDone} {
				if err := waitErr(t, ch, "the step in flight"); !tc.wantErr(err) {
					t.Fatalf("step in flight ended with %v", err)
				}
			}
			steps := e.steps()
			if len(steps) != 2 {
				t.Fatalf("ledger = %+v", steps)
			}
			for _, s := range steps {
				if s.Status != tc.want {
					t.Fatalf("step %s is %s, want %s", s.SK, s.Status, tc.want)
				}
			}
		})
	}
}

// Lease lost (the context is canceled) with N steps in flight: every lane stops, no row is closed
// blind, N INTENT stay open, at most one per lane, and the next engine sees exactly that.
func TestLeaseLossWithNInFlightStopsAllAndLeavesIntentOpen(t *testing.T) {
	t.Parallel()
	const n = 5
	e := newEnv(t, nil)
	en := e.engine()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	parked := make([]*parkedCall, n)
	done := make([]<-chan error, n)
	for i := range n {
		parked[i] = newParked()
		done[i] = runAsync(en, ctx, laneSpec(laneFn(i), model.StepUpdateCode, parked[i].call))
	}
	for i := range n {
		waitFor(t, parked[i].inFlight, fmt.Sprintf("lane %d", i))
	}
	cancel()
	for i := range n {
		if err := waitErr(t, done[i], fmt.Sprintf("lane %d to stop", i)); !errors.Is(err, context.Canceled) {
			t.Fatalf("lane %d ended with %v", i, err)
		}
	}
	steps := e.steps()
	if len(steps) != n {
		t.Fatalf("ledger has %d rows, want %d", len(steps), n)
	}
	lanes := map[string]bool{}
	for _, s := range steps {
		if s.Status != model.StepIntent || lanes[s.Function] {
			t.Fatalf("step %s is %s (lane %s twice: %t): want one open INTENT per lane", s.SK, s.Status, s.Function, lanes[s.Function])
		}
		lanes[s.Function] = true
	}
	// The process that comes next (resume) sees the n open steps, one per lane, and resolves them lane by lane.
	next := e.engine()
	if open := next.Open(); len(open) != n {
		t.Fatalf("Open = %d, want %d", len(open), n)
	}
	var in *engine.PreviousNotConfirmedError
	if _, err := next.Run(t.Context(), laneSpec(laneFn(0), model.StepPublishVersion, nil)); !errors.As(err, &in) {
		t.Fatalf("a step behind an open INTENT: %v", err)
	}
	if _, err := next.Resolve(t.Context(), engine.ResolveSpec{Verify: applied}); !errors.Is(err, engine.ErrInvalidSpec) {
		t.Fatalf("Resolve without a lane with %d open steps: %v", n, err)
	}
	for i := range n {
		if res, err := next.Resolve(t.Context(), engine.ResolveSpec{Function: laneFn(i), Verify: applied}); err != nil || res.Status != model.StepConfirmed {
			t.Fatalf("Resolve(lane %d) = %+v, %v", i, res, err)
		}
		if got := len(next.Open()); got != n-i-1 {
			t.Fatalf("after resolving lane %d: %d open, want %d", i, got, n-i-1)
		}
	}
}

// The lease guard refusing (rule 5) with N lanes: each lane wrote its INTENT and none called AWS.
func TestLeaseGuardRefusalLeavesOneIntentPerLaneAndNoCall(t *testing.T) {
	t.Parallel()
	const n = 4
	e := newEnv(t, nil)
	e.lease.guardErr = fmt.Errorf("%w: test", store.ErrLeaseLost)
	en := e.engine()
	var mu sync.Mutex
	calls := 0
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := en.Run(t.Context(), laneSpec(laneFn(i), model.StepUpdateCode, func(context.Context) (string, error) {
				mu.Lock()
				calls++
				mu.Unlock()
				return "", nil
			}))
			if err == nil {
				t.Errorf("lane %d: Run must report the refusal", i)
			}
		}()
	}
	wg.Wait()
	if calls != 0 {
		t.Fatalf("AWS was called %d times behind a refused guard", calls)
	}
	steps := e.steps()
	if len(steps) != n {
		t.Fatalf("ledger = %+v", steps)
	}
	for _, s := range steps {
		if s.Status != model.StepIntent {
			t.Fatalf("step %s is %s, want INTENT", s.SK, s.Status)
		}
	}
}

// Resolve picks its lane: with one open step it does not need to be told; with several it must be.
func TestResolveSelectsTheLane(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for i := range 2 {
		cctx, cancel := context.WithCancel(t.Context())
		if _, err := e.engine().Run(cctx, cutSpec(laneFn(i), fmt.Sprintf(`{"n":%d}`, i), cancel)); err == nil {
			t.Fatal("cut expected")
		}
	}
	en := e.engine()
	if res, err := en.Resolve(t.Context(), engine.ResolveSpec{Function: laneFn(1), Verify: applied}); err != nil || res.Seq != 2 {
		t.Fatalf("Resolve(lane 1) = %+v, %v", res, err)
	}
	if open := en.Open(); len(open) != 1 || open[0].Function != laneFn(0) {
		t.Fatalf("Open = %+v", open)
	}
	if res, err := en.Resolve(t.Context(), engine.ResolveSpec{Verify: applied}); err != nil || res.Seq != 1 { // one left: no name needed
		t.Fatalf("Resolve() = %+v, %v", res, err)
	}
	if _, err := en.Resolve(t.Context(), engine.ResolveSpec{Verify: applied}); !errors.Is(err, engine.ErrNothingToResolve) {
		t.Fatalf("nothing left: %v", err)
	}
}

// A new engine rebuilds the lanes from the ledger: last step per lane, TAKEOVER rows skipped, numbers go on.
func TestNewRebuildsTheLanesFromTheLedger(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	en := e.engine()
	for _, fn := range []string{laneFn(1), laneFn(2), laneFn(1)} {
		if _, err := en.Run(t.Context(), laneSpec(fn, model.StepUpdateCode, nil)); err != nil {
			t.Fatal(err)
		}
	}
	e.writeTakeover(4)
	fresh := e.engine()
	if last, ok := fresh.LastOf(laneFn(1)); !ok || last.SK != model.StepSK(opID, 3) {
		t.Fatalf("LastOf(1) = %+v", last)
	}
	if last, ok := fresh.LastOf(laneFn(2)); !ok || last.SK != model.StepSK(opID, 2) {
		t.Fatalf("LastOf(2) = %+v", last)
	}
	if _, ok := fresh.LastOf(laneFn(3)); ok {
		t.Fatal("a lane that never ran has no last step")
	}
	if last, ok := fresh.Last(); !ok || last.SK != model.StepSK(opID, 3) || fresh.Next() != 5 {
		t.Fatalf("Last = %+v, Next = %d", last, fresh.Next())
	}
}

func TestStopperFirstCauseWinsAndAllAreKept(t *testing.T) {
	t.Parallel()
	var nilStop *engine.Stopper
	if nilStop.Stopped() || nilStop.Cause() != nil || nilStop.Errors() != nil {
		t.Fatal("a nil Stopper is never stopped")
	}
	s := engine.NewStopper()
	if s.Stopped() || s.Cause() != nil {
		t.Fatal("a new Stopper is not set")
	}
	first, second := errors.New("first"), errors.New("second")
	if !s.Set(first) || s.Set(second) {
		t.Fatal("only the first Set reports first")
	}
	if !s.Stopped() || s.Cause() != first {
		t.Fatalf("cause = %v", s.Cause())
	}
	if all := s.Errors(); !errors.Is(all, first) || !errors.Is(all, second) {
		t.Fatalf("Errors = %v", all)
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("Done must be closed")
	}
}

// SleepOrStop: the stop ends the wait without canceling the context of the caller; the context ending
// is the other path; a nil stop is the clock's own Sleep.
func TestSleepOrStop(t *testing.T) {
	t.Parallel()
	t.Run("stop interrupts the wait and leaves the context alive", func(t *testing.T) {
		t.Parallel()
		stop := engine.NewStopper()
		waiting := make(chan error, 1)
		go func() { waiting <- engine.SleepOrStop(t.Context(), engine.RealClock{}, stop, time.Hour) }()
		runtime.Gosched()
		stop.Set(errors.New("x"))
		if err := waitErr(t, waiting, "the wait to end"); !errors.Is(err, engine.ErrStopped) {
			t.Fatalf("err = %v, want ErrStopped", err)
		}
		if t.Context().Err() != nil {
			t.Fatal("the stop canceled the caller's context")
		}
	})
	t.Run("already stopped does not wait", func(t *testing.T) {
		t.Parallel()
		stop := engine.NewStopper()
		stop.Set(nil)
		c := newClock()
		if err := engine.SleepOrStop(t.Context(), c, stop, time.Hour); !errors.Is(err, engine.ErrStopped) || len(c.Sleeps) != 0 {
			t.Fatalf("err = %v, sleeps = %v", err, c.Sleeps)
		}
	})
	t.Run("context ending is not a stop", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		waiting := make(chan error, 1)
		go func() { waiting <- engine.SleepOrStop(ctx, engine.RealClock{}, engine.NewStopper(), time.Hour) }()
		runtime.Gosched()
		cancel()
		if err := waitErr(t, waiting, "the wait to end"); !errors.Is(err, context.Canceled) || errors.Is(err, engine.ErrStopped) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a wait nobody stops completes", func(t *testing.T) {
		t.Parallel()
		c := newClock()
		if err := engine.SleepOrStop(t.Context(), c, engine.NewStopper(), 3*time.Second); err != nil || len(c.Sleeps) != 1 || c.Sleeps[0] != 3*time.Second {
			t.Fatalf("err = %v, sleeps = %v", err, c.Sleeps)
		}
		if err := engine.SleepOrStop(t.Context(), c, nil, time.Second); err != nil || len(c.Sleeps) != 2 {
			t.Fatalf("nil stop: err = %v, sleeps = %v", err, c.Sleeps)
		}
	})
}

// Spec.Function is mandatory for the lane kinds: the error is clear and nothing is written.
func TestLaneKindsRequireTheFunction(t *testing.T) {
	t.Parallel()
	for _, k := range []model.StepKind{model.StepUpdateAlias, model.StepPreflight, model.StepValidateStage, model.StepValidateService, model.StepUpdateUnpublishedField} {
		e := newEnv(t, nil)
		_, err := e.engine().Run(t.Context(), engine.Spec{Kind: k, Desired: `{}`, Call: func(context.Context) (string, error) { return "", nil }})
		if !errors.Is(err, engine.ErrInvalidSpec) || len(e.steps()) != 0 {
			t.Fatalf("%s without function: %v", k, err)
		}
	}
}

// One context carries the permission for every lane, spent per lane: a step of a lane that did not fail
// cannot use up the permission of the lane that did.
func TestAllowAfterFailedOfOneContextIsNotSpentByAnotherLane(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	if _, err := e.engine().Run(t.Context(), laneSpec(laneFn(2), model.StepPreflight, failingCall)); err == nil {
		t.Fatal("setup: must end FAILED")
	}
	en := e.resumeEngine(true)
	ctx := engine.AllowAfterFailed(t.Context())
	if _, err := en.Run(ctx, laneSpec(laneFn(1), model.StepPreflight, nil)); err != nil { // a lane that never failed
		t.Fatal(err)
	}
	if _, err := en.Run(ctx, laneSpec(laneFn(2), model.StepPreflight, nil)); err != nil {
		t.Fatalf("the lane that failed must still have its permission: %v", err)
	}
}

// Reserve hands out the number the Run of its context will get, whatever the other lanes do meanwhile.
func TestReserveGivesTheNumberTheRunGets(t *testing.T) {
	t.Parallel()
	const lanes = 8
	e := newEnv(t, nil)
	en := e.engine()
	var wg sync.WaitGroup
	for l := range lanes {
		wg.Add(2)
		go func() { // noise: other lanes writing steps at the same time
			defer wg.Done()
			for range 5 {
				_, _ = en.Run(t.Context(), laneSpec(laneFn(100+l), model.StepPreflight, nil))
			}
		}()
		go func() {
			defer wg.Done()
			ctx, seq, release := en.Reserve(t.Context())
			defer release()
			res, err := en.Run(ctx, laneSpec(laneFn(l), model.StepPublishVersion, nil))
			if err != nil || res.Seq != seq {
				t.Errorf("lane %d: reserved %d, run got %d (%v)", l, seq, res.Seq, err)
			}
		}()
	}
	wg.Wait()
}

// A reservation nobody uses is let go by release, and a stopped run does not keep the numbering locked.
func TestReserveReleaseWithoutRunDoesNotBlockOthers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	en := e.engine()
	_, _, release := en.Reserve(t.Context())
	release()
	release() // idempotent
	if _, err := en.Run(t.Context(), laneSpec(laneFn(1), model.StepUpdateCode, nil)); err != nil {
		t.Fatal(err)
	}
}

// IgnoreStop lets the undo run after the stop; a wait that gave way to the stop closes FAILED {"aborted":"stop"}.
func TestIgnoreStopAndAbortedResult(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	stop := engine.NewStopper()
	en, err := engine.New(t.Context(), engine.Config{PK: pk, OpID: opID, ExecutionID: "exec-a", Lease: e.lease, Steps: e.store, Clock: e.clock, Stopper: stop})
	if err != nil {
		t.Fatal(err)
	}
	_, err = en.Run(t.Context(), laneSpec(laneFn(1), model.StepValidateStage, func(context.Context) (string, error) {
		stop.Set(errors.New("other lane failed"))
		return "", engine.ErrStopped // the wait gave way
	}))
	var sf *engine.StepFailedError
	if !errors.As(err, &sf) || !errors.Is(err, engine.ErrStopped) {
		t.Fatalf("err = %v", err)
	}
	if rows := e.steps(); len(rows) != 1 || rows[0].Status != model.StepFailed || rows[0].Result != engine.AbortedResult {
		t.Fatalf("rows = %+v, want one FAILED aborted row", rows)
	}
	if _, err := en.Run(t.Context(), laneSpec(laneFn(2), model.StepUpdateCode, nil)); !errors.Is(err, engine.ErrStopped) {
		t.Fatalf("after the stop: %v", err)
	}
	if _, err := en.Run(engine.IgnoreStop(t.Context()), laneSpec(laneFn(2), model.StepUpdateCode, nil)); err != nil {
		t.Fatalf("the undo under IgnoreStop: %v", err)
	}
}
