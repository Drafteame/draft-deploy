package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// pLambda wraps the Lambda of the fake with a hook on the three mutating calls the parallel phases make. The hook may
// block (to park a worker mid-step), fail the call (the error is returned INSTEAD of calling AWS) or count.
type pLambda struct {
	shaLambda
	hook     func(method, function string) error
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (l *pLambda) enter(method string, fn *string) (func(), error) {
	n := l.inFlight.Add(1)
	for {
		p := l.peak.Load()
		if n <= p || l.peak.CompareAndSwap(p, n) {
			break
		}
	}
	done := func() { l.inFlight.Add(-1) }
	if l.hook != nil {
		if err := l.hook(method, aws.ToString(fn)); err != nil {
			done()
			return nil, err
		}
	}
	return done, nil
}

func (l *pLambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	done, err := l.enter("UpdateFunctionCode", in.FunctionName)
	if err != nil {
		return nil, err
	}
	defer done()
	return l.shaLambda.UpdateFunctionCode(ctx, in, o...)
}

func (l *pLambda) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	done, err := l.enter("PublishVersion", in.FunctionName)
	if err != nil {
		return nil, err
	}
	defer done()
	return l.shaLambda.PublishVersion(ctx, in, o...)
}

func (l *pLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	done, err := l.enter("UpdateAlias", in.FunctionName)
	if err != nil {
		return nil, err
	}
	defer done()
	return l.shaLambda.UpdateAlias(ctx, in, o...)
}

// parService is n functions f00.. with new code ready, on the fake. Direct strategy and the pool size c.
func parService(t *testing.T, n, c int) (*env, Input, *pLambda, Deps) {
	t.Helper()
	e := newEnv(t)
	var fns []pkgFn
	for i := range n {
		k := fmt.Sprintf("f%02d", i)
		e.serverlessFn(k, "code-"+k)
		fns = append(fns, pkgFn{key: k, code: "code-" + k + "-2"})
	}
	e.seedService()
	h := e.uploadPkg(i64(1), fns...)
	d := e.cbvDeps(cbvTraffic(0))
	pl := &pLambda{shaLambda: d.Clients.Lambda.(shaLambda)}
	d.Clients.Lambda, d.Clients.Reader = pl, pl
	in := e.execInput(h, "x1")
	in.Strategy, in.Concurrency = deployer.RolloutStrategyDirect, c
	return e, in, pl, d
}

func (e *env) requireAliasesOn(t *testing.T, n int, version string) {
	t.Helper()
	for i := range n {
		if v := e.aliasVersion(t, fmt.Sprintf("f%02d", i)); v != version {
			t.Fatalf("alias of f%02d serves %q, want %q", i, v, version)
		}
	}
}

// requireQuiet: nothing open in the ledger (rows INTENT or UNKNOWN).
func requireQuiet(t *testing.T, rows []model.Step) {
	t.Helper()
	for _, r := range rows {
		if !r.Status.IsClosed() {
			t.Fatalf("step %s (%s %s) is still %s", r.SK, r.Kind, r.Function, r.Status)
		}
	}
}

// Phases: every function is built and preflighted (B1) before any alias moves, every alias moves before the
// validation rows, and the spaced pings of the direct flow wait on the clock.
func TestParallelDirectRunsInPhases(t *testing.T) {
	e, in, pl, d := parService(t, 4, 3)
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	rows := e.steps(t, rep.OperationID)
	requireAllConfirmed(t, rows)
	kinds := stepKinds(rows)
	lastPre, firstAlias, lastAlias, firstVal := -1, -1, -1, -1
	for i, k := range kinds {
		switch k {
		case model.StepPreflight:
			lastPre = i
		case model.StepUpdateAlias:
			lastAlias = i
			if firstAlias < 0 {
				firstAlias = i
			}
		case model.StepValidateService:
			if firstVal < 0 {
				firstVal = i
			}
		}
	}
	if !(lastPre < firstAlias && lastAlias < firstVal) || len(kinds)-firstVal != 4 {
		t.Fatalf("not in phases: %v", kinds)
	}
	e.requireAliasesOn(t, 4, "2")
	gaps := 0
	for _, d := range e.clk.slept() {
		if d == settleGap {
			gaps++
		}
	}
	if gaps != settleRounds-1 {
		t.Fatalf("the spaced pings waited %d gaps, want %d", gaps, settleRounds-1)
	}
	if pl.peak.Load() > 3 {
		t.Fatalf("%d calls in flight, the pool is 3", pl.peak.Load())
	}
}

// groupBarrier lets calls through only when `size` of them are in the call at once: a serial executor deadlocks
// on it (the timeout fails the call), so passing proves the work really ran in the pool, with no dependence on wall time.
type groupBarrier struct {
	mu      sync.Mutex
	size    int
	arrived int
	waves   map[int]chan struct{}
}

func (b *groupBarrier) wait() error {
	b.mu.Lock()
	if b.waves == nil {
		b.waves = map[int]chan struct{}{}
	}
	w := b.arrived / b.size
	b.arrived++
	ch := b.waves[w]
	if ch == nil {
		ch = make(chan struct{})
		b.waves[w] = ch
	}
	if b.arrived%b.size == 0 {
		close(ch)
	}
	b.mu.Unlock()
	select {
	case <-ch:
		return nil
	case <-time.After(20 * time.Second):
		return errors.New("barrier: the group never filled (the calls are not running in parallel)")
	}
}

// 50 functions, pool of 10: five full waves of code updates and five of alias moves. The wall clock does not
// grow with the number of functions: the barrier only opens when 10 are in flight together, so 50 functions take 5
// waves, never 50 serial calls.
func TestParallel50FunctionsRunInWavesOfTen(t *testing.T) {
	e, in, pl, d := parService(t, 50, 10)
	code, move := &groupBarrier{size: 10}, &groupBarrier{size: 10}
	pl.hook = func(method, _ string) error {
		switch method {
		case "UpdateFunctionCode":
			return code.wait()
		case "UpdateAlias":
			return move.wait()
		}
		return nil
	}
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	if p := pl.peak.Load(); p != 10 {
		t.Fatalf("peak in flight = %d, want exactly the pool size 10", p)
	}
	rows := e.steps(t, rep.OperationID)
	requireAllConfirmed(t, rows)
	if len(rows) != 50*5 {
		t.Fatalf("%d rows, want 250", len(rows))
	}
	e.requireAliasesOn(t, 50, "2")
}

// Fault injection: one rejected call at each mutating step of each of 3 functions running in parallel. Before any
// alias moves the operation ends FAILED; an alias move rejected ends FAILED when no other had moved and
// ROLLED_BACK when one had; in every case every alias is back on version 1, no row is left open and the service is free.
func TestParallelRejectedCallAtEveryStepEndsFailedOrRolledBack(t *testing.T) {
	for _, method := range []string{"UpdateFunctionCode", "PublishVersion", "UpdateAlias"} {
		for _, victim := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s/f%02d", method, victim), func(t *testing.T) {
				e, in, pl, d := parService(t, 3, 3)
				before := e.cbvState(t)
				name := e.names[fmt.Sprintf("f%02d", victim)]
				pl.hook = func(m, fn string) error {
					if m == method && fn == name {
						return deniedErr(m)
					}
					return nil
				}
				rep, err := Deploy(t.Context(), d, in)
				if err == nil {
					t.Fatalf("the deploy ended well: %+v", rep)
				}
				e.requireAliasesOn(t, 3, "1")
				rows := e.steps(t, rep.OperationID)
				requireQuiet(t, rows)
				switch rep.Result {
				case string(model.OpFailed):
					requireFree(t, e.cbvState(t), before.generation)
					if rep.FailedStep == 0 || rows[rep.FailedStep-1].Status != model.StepFailed {
						t.Fatalf("failedStep %d is not the FAILED row: %+v", rep.FailedStep, rows)
					}
				case string(model.OpRolledBack):
					if method != "UpdateAlias" {
						t.Fatalf("ROLLED_BACK although no alias could have moved before %s", method)
					}
					requireFree(t, e.cbvState(t), before.generation+1)
				default:
					t.Fatalf("result %s (%v)", rep.Result, err)
				}
			})
		}
	}
}

// One function fails while the others are mid-step: b is parked inside its UpdateFunctionCode, a's PublishVersion is
// rejected, then b is let go. b finishes the call in flight (its row is CONFIRMED) and starts nothing new (no PUBLISH
// row), nothing moved, FAILED, no row open.
func TestParallelFailureLetsTheStepInFlightFinishAndStartsNothingNew(t *testing.T) {
	e, in, pl, d := parService(t, 3, 3)
	before := e.cbvState(t)
	a, b := e.names["f00"], e.names["f01"]
	failed, parked := make(chan struct{}), make(chan struct{})
	var parkedOnce sync.Once
	pl.hook = func(m, fn string) error {
		switch {
		case m == "PublishVersion" && fn == a:
			defer close(failed)
			// b must be inside its call before a fails: the lanes start in any order, and a lane that
			// started after the stop would have no step in flight at all.
			select {
			case <-parked:
			case <-time.After(30 * time.Second):
				t.Error("b never reached UpdateFunctionCode")
			}
			return deniedErr(m)
		case m == "UpdateFunctionCode" && fn == b:
			parkedOnce.Do(func() { close(parked) })
			<-failed
			time.Sleep(100 * time.Millisecond) // the stop is set right after the failure returns
		}
		return nil
	}
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpFailed) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	requireFree(t, e.cbvState(t), before.generation)
	e.requireAliasesOn(t, 3, "1")
	rows := e.steps(t, rep.OperationID)
	requireQuiet(t, rows)
	var bCode, bPublish bool
	for _, r := range rows {
		if r.Function == b && r.Kind == model.StepUpdateCode && r.Status == model.StepConfirmed {
			bCode = true
		}
		if r.Function == b && r.Kind == model.StepPublishVersion {
			bPublish = true
		}
	}
	if !bCode || bPublish {
		t.Fatalf("b's step in flight confirmed=%v, a step started after the stop=%v: %+v", bCode, bPublish, rows)
	}
}

// Lease lost with 3 workers in flight: all three are inside UpdateFunctionCode when another process takes the
// lease. Each in-flight call is one the process had already sent; none of them can write its confirmation and nothing
// else is started: three INTENT rows (one per lane), no later row, no later AWS mutation. BLOCKED/IN_PROGRESS with the
// lease lost, never a blind write.
func TestParallelLeaseLostWithThreeInFlight(t *testing.T) {
	e, in, pl, d := parService(t, 3, 3)
	s := cdbRun(t, d, in)
	s.renewer.Stop() // frozen: it does not renew
	thief, err := store.NewOwner(9999, 1, "thief")
	if err != nil {
		t.Fatal(err)
	}
	gate := &groupBarrier{size: 3}
	var once sync.Once
	pl.hook = func(m, _ string) error {
		if m != "UpdateFunctionCode" {
			return nil
		}
		if err := gate.wait(); err != nil { // all three are in the call
			return err
		}
		once.Do(func() { e.cdbTakeOver(t, thief) })
		return nil
	}
	res, xerr := s.Execute()
	if !errors.Is(xerr, store.ErrLeaseLost) {
		t.Fatalf("err = %v, want the lease lost", xerr)
	}
	rows := e.steps(t, res.OpID)
	var open []string
	for _, r := range rows {
		if r.Kind != model.StepUpdateCode || r.Status != model.StepIntent {
			t.Fatalf("unexpected row %+v", r)
		}
		open = append(open, r.Function)
	}
	slices.Sort(open)
	if len(open) != 3 || open[0] == open[1] || open[1] == open[2] {
		t.Fatalf("rows = %+v, want one INTENT per lane", rows)
	}
	if n := e.lam.CallCount("PublishVersion"); n != 3 { // only the ones of the seed
		t.Fatalf("PublishVersion called %d times", n)
	}
}

// A step the stop reaches inside a wait that mutates nothing closes FAILED {"aborted":"stop"} and is not the cause:
// a is parked in the sleep of its stage validation when b's move is rejected; the stop wakes the sleep, the row of a is
// aborted, the cause is b's rejected UpdateAlias, and the alias of a (moved to 50 percent) is restored.
func TestParallelStopAbortsTheStageWaitAndIgnoresItAsCause(t *testing.T) {
	e, in, pl, d := parService(t, 2, 2)
	in.Strategy = deployer.RolloutStrategyGradual
	in.Rollout.Steps = []int{50, 100}
	b := e.names["f01"]
	var parked atomic.Bool
	d.Sleep = func(ctx context.Context, dur time.Duration) error {
		if dur == in.Rollout.Interval {
			parked.Store(true)
			<-ctx.Done() // only the stop (or a lost lease) ends this wait
			return ctx.Err()
		}
		return e.clk.Sleep(ctx, dur)
	}
	pl.hook = func(m, fn string) error {
		if m == "UpdateAlias" && fn == b {
			for !parked.Load() {
				time.Sleep(time.Millisecond)
			}
			return deniedErr(m)
		}
		return nil
	}
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	rows := e.steps(t, rep.OperationID)
	requireQuiet(t, rows)
	e.requireAliasesOn(t, 2, "1")
	aborted := false
	for _, r := range rows {
		if r.Kind == model.StepValidateStage && r.Status == model.StepFailed && r.Result == `{"aborted":"stop"}` {
			aborted = true
		}
	}
	if !aborted {
		t.Fatalf("no VALIDATE_STAGE closed {\"aborted\":\"stop\"}: %+v", rows)
	}
}

func TestInputConcurrencyIsValidated(t *testing.T) {
	for n, ok := range map[int]bool{-1: false, 0: true, 1: true, 25: true, 26: false} {
		err := Input{Service: "s", Stage: "d", Account: "1", Region: "r", PackageHash: "h", Owner: store.Owner{Name: "o", RunID: "1"}, ReleaseSHA: rSHA, Concurrency: n}.validate()
		if ok != (err == nil) && (ok || !errors.Is(err, ErrInvalidInput)) {
			t.Fatalf("concurrency %d: err = %v", n, err)
		}
	}
}
