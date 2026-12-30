package run

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The parallel executor (contract-15, design 5.1 and 3.6). The plan keeps its order; this file derives the phases
// from it:
//
//	P0  global steps before the functions (ENSURE_IAM, SYNC_SECRETS)
//	P1  build: per function, in the pool, every lane step up to PREFLIGHT (CREATE_FUNCTION, UPDATE_CODE,
//	    UPDATE_PUBLISHED_CONFIG, fields, PUBLISH_VERSION, PREFLIGHT); a function with no UPDATE_ALIAS runs all of it here
//	B1  join: everything built and preflighted, nobody moved traffic (not a ledger step: derived from rows + AWS)
//	P2  release: per function, in the pool, from UPDATE_ALIAS on; then the spaced pings of the direct flow
//	P3  tail: RECONCILE_HTTP_API, SYNC_TRIGGERS (one at a time), VALIDATE_SERVICE per function in the pool, deletes
//
// Atomic failure policy: the first definite failure sets the cooperative stop (never a context cancel), the workers
// finish the call in flight and start nothing new, and after the join every moved alias is restored in the pool.

const (
	// settleRounds and settleGap are the spaced final pings of the direct flow: each round pings the NEW version
	// of every moved function by qualifier, settleGap after the previous one.
	settleRounds = 3
	settleGap    = 3 * time.Second
)

// laneSteps are the steps of one function, split at its UPDATE_ALIAS.
type laneSteps struct {
	key            string
	build, release []PlanStep
}

// splitPlan derives the phases from the plan order (see the file comment).
func (x *executor) splitPlan() (pre []PlanStep, lanes []*laneSteps, tail []PlanStep) {
	byKey := map[string]*laneSteps{}
	moved := map[string]bool{}
	for _, ps := range x.plan.Steps {
		switch ps.Kind {
		case model.StepEnsureIAM, model.StepSyncSecrets:
			pre = append(pre, ps)
		case model.StepReconcileHTTPAPI, model.StepSyncTriggers, model.StepValidateService, model.StepDeleteFunction:
			tail = append(tail, ps)
		default:
			l := byKey[ps.Function]
			if l == nil {
				l = &laneSteps{key: ps.Function}
				byKey[ps.Function] = l
				lanes = append(lanes, l)
			}
			if ps.Kind == model.StepUpdateAlias {
				moved[ps.Function] = true
			}
			if moved[ps.Function] {
				l.release = append(l.release, ps)
			} else {
				l.build = append(l.build, ps)
			}
		}
	}
	return pre, lanes, tail
}

// laneFailure is a function whose lane failed.
type laneFailure struct {
	key string
	err error
}

// workerPanicError is a panic of a worker (a bug): the run stops and BLOCKS with the open rows.
type workerPanicError struct{ v any }

func (e *workerPanicError) Error() string { return fmt.Sprintf("run: a worker panicked: %v", e.v) }

// forEach runs fn(0..n-1) in a pool of Input.Concurrency workers (a channel semaphore; nothing is held while a worker
// sleeps) and returns the error of each. With honorStop (the forward phases) the first error sets the cooperative
// stop and no item starts after it; without it (the restore) every item runs. A canceled context also stops the
// dispatch. A panic of a worker is an error of its item.
func (x *executor) forEach(n int, honorStop bool, fn func(i int) error) []error {
	errs := make([]error, n)
	sem := make(chan struct{}, x.r.in.concurrency())
	stop := x.kit.Stopper
	var wg sync.WaitGroup
dispatch:
	for i := range n {
		if x.ctx.Err() != nil || (honorStop && stop.Stopped()) {
			break
		}
		if honorStop {
			select {
			case sem <- struct{}{}:
			case <-stop.Done():
				break dispatch
			case <-x.ctx.Done():
				break dispatch
			}
			if stop.Stopped() {
				<-sem
				break
			}
		} else {
			sem <- struct{}{}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if v := recover(); v != nil {
					errs[i] = &workerPanicError{v: v}
					if honorStop {
						stop.Set(errs[i])
					}
				}
			}()
			if err := fn(i); err != nil {
				errs[i] = err
				if honorStop && !errors.Is(err, engine.ErrStopped) {
					stop.Set(err)
				}
			}
		}()
	}
	wg.Wait()
	return errs
}

// failures turns the errors of a pooled pass into lane failures: a worker that gave way to the stop is not one.
func failures(keys []string, errs []error) []laneFailure {
	var out []laneFailure
	for i, err := range errs {
		if err != nil && !errors.Is(err, engine.ErrStopped) {
			out = append(out, laneFailure{key: keys[i], err: err})
		}
	}
	return out
}

// runLanes runs the steps pick gives of every lane, one lane per worker, in lane order.
func (x *executor) runLanes(lanes []*laneSteps, pick func(*laneSteps) []PlanStep) []laneFailure {
	var work []*laneSteps
	var keys []string
	for _, l := range lanes {
		if len(pick(l)) > 0 {
			work = append(work, l)
			keys = append(keys, l.key)
		}
	}
	errs := x.forEach(len(work), true, func(i int) error {
		for _, ps := range pick(work[i]) {
			if x.kit.Stopper.Stopped() {
				return nil // start nothing new
			}
			if err := x.ctx.Err(); err != nil {
				return err
			}
			if err := x.step(ps); err != nil {
				x.noteFailedOf(work[i].key)
				return err
			}
			switch ps.Kind {
			case model.StepPublishVersion:
				x.r.prog.functionPublished()
			case model.StepUpdateAlias:
				x.r.prog.aliasMoved()
			}
		}
		return nil
	})
	return failures(keys, errs)
}

// executeParallel is execute() for Input.Concurrency above 1 (see the file comment).
func (x *executor) executeParallel() (*Result, error) {
	x.parallel = true
	pre, lanes, tail := x.splitPlan()
	for _, ps := range pre {
		if err := x.ctx.Err(); err != nil {
			return x.fail(err)
		}
		if err := x.enterPhase(ps.Kind); err != nil {
			return x.fail(err)
		}
		if err := x.step(ps); err != nil {
			return x.failStep(err)
		}
	}
	// P1: build.
	x.r.prog.publishBegin(countSteps(lanes, model.StepPublishVersion))
	if first, ok := firstOf(lanes, func(l *laneSteps) []PlanStep { return l.build }); ok {
		if err := x.enterPhase(first.Kind); err != nil {
			return x.fail(err)
		}
	}
	if f := x.runLanes(lanes, func(l *laneSteps) []PlanStep { return l.build }); len(f) > 0 {
		return x.failParallel(f)
	}
	if err := x.ctx.Err(); err != nil {
		return x.fail(err)
	}
	x.r.prog.publishDone()
	// B1: every function built and preflighted, nobody moved.
	// P2: release.
	if first, ok := firstOf(lanes, func(l *laneSteps) []PlanStep { return l.release }); ok {
		if err := x.enterPhase(first.Kind); err != nil {
			return x.fail(err)
		}
	}
	rp, err := x.rolloutPlan(lanes)
	if err != nil {
		return x.fail(err)
	}
	x.r.prog.swapBegin(countSteps(lanes, model.StepUpdateAlias))
	if rp != nil && rp.Strategy != config.StrategyDirect {
		if f := x.releaseStaged(lanes, rp); len(f) > 0 {
			return x.failParallel(f)
		}
		x.r.prog.live(" (gradual)")
	} else {
		if f := x.runLanes(lanes, func(l *laneSteps) []PlanStep { return l.release }); len(f) > 0 {
			return x.failParallel(f)
		}
		x.r.prog.live("")
		if f := x.settle(lanes, rp); len(f) > 0 {
			return x.failParallel(f)
		}
		if rp != nil && rp.Watch > 0 {
			x.r.prog.note(telemetry.SpanTrafficSwap, "watching CloudWatch for %s", rp.Watch)
			if f := x.sharedWindow(lanes, rp, telemetry.StageInfo{Percent: 100, Bake: true}, rp.Watch, rp.MetricsWindow, nil); len(f) > 0 {
				return x.failParallel(f)
			}
		}
	}
	x.r.prog.swapDone()
	// P3: tail. The steps are timed and logged by kind, whether the tail ends or stops early.
	tailStart := x.r.clk.Now()
	st := newTailStats()
	if done, res, err := x.runTail(tail, st); done {
		st.log(x)
		return res, err
	}
	st.log(x)
	res, err := x.finish()
	if err == nil {
		x.r.prog.finalizeDone(tailStart)
	}
	return res, err
}

// runTail runs the tail steps in order, timing each one into st. done is true when the tail ended the
// operation (a failure or a cancel) with res and err; false when every step ran.
func (x *executor) runTail(tail []PlanStep, st *tailStats) (done bool, res *Result, err error) {
	for _, ps := range tail {
		if err := x.ctx.Err(); err != nil {
			res, err := x.fail(err)
			return true, res, err
		}
		if err := x.enterPhase(ps.Kind); err != nil {
			res, err := x.fail(err)
			return true, res, err
		}
		var f []laneFailure
		var stepErr error
		t := x.timeStep(func() {
			if ps.Kind == model.StepValidateService {
				f = x.validateServiceParallel()
			} else {
				stepErr = x.step(ps)
			}
		})
		st.add(ps, t)
		if stepErr != nil {
			x.noteFailedOf(ps.Function)
			f = []laneFailure{{key: ps.Function, err: stepErr}}
			x.kit.Stopper.Set(stepErr)
		}
		if len(f) > 0 {
			res, err := x.failParallel(f)
			return true, res, err
		}
	}
	return false, nil, nil
}

// countSteps is how many steps of kind the lanes have.
func countSteps(lanes []*laneSteps, kind model.StepKind) int {
	n := 0
	for _, l := range lanes {
		for _, ps := range append(append([]PlanStep(nil), l.build...), l.release...) {
			if ps.Kind == kind {
				n++
			}
		}
	}
	return n
}

// firstOf is the first step of the first lane that has one.
func firstOf(lanes []*laneSteps, pick func(*laneSteps) []PlanStep) (PlanStep, bool) {
	for _, l := range lanes {
		if s := pick(l); len(s) > 0 {
			return s[0], true
		}
	}
	return PlanStep{}, false
}

// validateServiceParallel is the VALIDATE_SERVICE step of every function of the validation set, in the pool (the rows
// are adjacent lanes, as X5 and X8 need).
func (x *executor) validateServiceParallel() []laneFailure {
	set := x.validationSet()
	keys := make([]string, len(set))
	for i, kp := range set {
		keys[i] = kp.key
	}
	return failures(keys, x.forEach(len(set), true, func(i int) error {
		if err := x.validateOne(set[i]); err != nil {
			x.noteFailedOf(set[i].key)
			return err
		}
		return nil
	}))
}

// settle is the spaced final pings of the direct flow: after every alias is at 100 percent, settleRounds rounds, settleGap
// apart, ping the NEW version of each moved function by qualifier (never the alias: it is the version that must
// answer). Nothing here writes a step, so the waits give way to the stop; a failed ping is a failure of that
// function with its alias moved (the restore follows).
func (x *executor) settle(lanes []*laneSteps, rp *strategy.Plan) []laneFailure {
	rounds, gap := settleRounds, settleGap
	if rp != nil {
		rounds, gap = rp.FinalPings, rp.PingSpacing
	}
	type target struct {
		key string
		ps  PlanStep
	}
	var ts []target
	for _, l := range lanes {
		ps, ok := x.aliasStep(l.key)
		if !ok || ps.Spec.Alias == nil || (ps.Spec.Alias.Strategy != deployer.RolloutStrategyDirect && !x.forceDirect) || !ps.Spec.Alias.Health.Enabled {
			continue
		}
		ts = append(ts, target{key: l.key, ps: ps})
	}
	if len(ts) == 0 || x.kit.Alias == nil {
		return nil
	}
	keys := make([]string, len(ts))
	for i, t := range ts {
		keys[i] = t.key
	}
	for round := range rounds {
		if round > 0 {
			if err := engine.SleepOrStop(x.ctx, x.r.clk, x.kit.Stopper, gap); err != nil {
				if errors.Is(err, engine.ErrStopped) {
					return nil
				}
				return []laneFailure{{key: "", err: err}}
			}
		}
		errs := x.forEach(len(ts), true, func(i int) error {
			p, _, err := x.params(ts[i].ps)
			if err != nil {
				return err
			}
			if err := x.kit.Engine.GuardCall(); err != nil {
				return err
			}
			return x.kit.Alias.Healthcheck(x.ctx, p, p.Version)
		})
		if f := failures(keys, errs); len(f) > 0 {
			return f
		}
	}
	return nil
}

// failParallel ends a run in which lanes failed (the workers have stopped: the ledger is quiescent). The cause is the
// failure of the LOWEST ledger step; the other failures go to the warnings (names only). Then the close table of the
// contract: a lost lease is BLOCKED (failStep), a lane row left open is BLOCKED AWS_RESULT_UNKNOWN at the lowest open
// step, and otherwise failStep's own rules (FAILED, ROLLED_BACK, BLOCKED) with the pooled restore.
func (x *executor) failParallel(fails []laneFailure) (*Result, error) {
	x.warnSecretsStay()
	best := 0
	seqs := make([]int64, len(fails))
	for i, f := range fails {
		seqs[i] = x.failureSeq(f)
		if seqs[i] < seqs[best] {
			best = i
		}
	}
	cause := fails[best].err
	for _, f := range fails {
		x.noteLaneCause(f.key, f.err)
	}
	x.mu.Lock()
	row, has := x.failedRows[fails[best].key]
	if has {
		x.failedRow = &row
	} else {
		x.failedRow = nil
	}
	x.rowFixed = true
	x.mu.Unlock()
	var also []AlsoFailed
	for i, f := range fails {
		if i != best {
			x.warn(fmt.Sprintf("function %q also failed; the cause of the operation is the failure of the lowest ledger step", f.key))
			also = append(also, AlsoFailed{Function: x.failedName(f), Reason: ShortReason(f.err)})
		}
	}
	if open := x.kit.Engine.Open(); len(open) > 0 && x.ctx.Err() == nil {
		return x.block(model.BlockAWSResultUnknown, lowestSeq(open), errors.Join(cause, &RestoreError{Pending: true}))
	}
	res, err := x.failStep(cause)
	if err != nil && len(also) > 0 {
		err = &AlsoFailedError{Err: err, Also: also} // the semantics are the cause's; the others only reach the outcome
	}
	return res, err
}

// failedName is the AWS function name of a failed lane: the one its error names, or the one of its plan.
func (x *executor) failedName(f laneFailure) string {
	var hc *alias.HealthcheckError
	var val *alias.ValidationError
	switch {
	case errors.As(f.err, &hc) && hc.Function != "":
		return hc.Function
	case errors.As(f.err, &val) && val.Function != "":
		return val.Function
	}
	if p, _, _, err := x.splits(f.key); err == nil && p.Function != "" {
		return p.Function
	}
	return f.key
}

// failureSeq is the ledger step a failure is about, MaxInt64 when it has none (a failed ping, a panic).
func (x *executor) failureSeq(f laneFailure) int64 {
	var sf *engine.StepFailedError
	var un *engine.UnknownError
	switch {
	case errors.As(f.err, &sf):
		return sf.Seq
	case errors.As(f.err, &un):
		return un.Seq
	}
	x.mu.Lock()
	row, ok := x.failedRows[f.key]
	x.mu.Unlock()
	if ok {
		if n := stepSeq(row); n > 0 {
			return n
		}
	}
	return math.MaxInt64
}
