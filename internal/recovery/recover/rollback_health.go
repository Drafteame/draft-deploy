package recover

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// defaultRollbackConcurrency and maxRollbackConcurrency bound the pool of the aliases that go back
// (RollbackInput.Concurrency; the same defaults as the forward deploy, design 3.3).
const (
	defaultRollbackConcurrency = 10
	maxRollbackConcurrency     = 25
)

// concurrency is the size of the pool: the input when it is in range, the default otherwise.
func (in RollbackInput) concurrency() int {
	switch {
	case in.Concurrency <= 0:
		return defaultRollbackConcurrency
	case in.Concurrency > maxRollbackConcurrency:
		return maxRollbackConcurrency
	}
	return in.Concurrency
}

// errWorkerDied: a worker ended without finishing its item (a panic, or runtime.Goexit in a test that kills the
// process). The item is never read as done.
var errWorkerDied = errors.New("recover: a rollback worker ended without finishing")

// boundedEach runs fn(0..n-1) with at most `workers` at a time and returns when all are done. It never stops
// early: every item runs (the callers decide what a failure means after the join). The result has errWorkerDied
// (or the panic) at the index of an item whose fn did not return.
func boundedEach(workers, n int, fn func(i int)) []error {
	if workers < 1 {
		workers = 1
	}
	died := make([]error, n)
	var exited atomic.Bool // a worker left through runtime.Goexit (the process-kill of the cut tests)
	var wg sync.WaitGroup
	sem := make(chan struct{}, workers)
	for i := range n {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			finished := false
			defer func() {
				if rec := recover(); rec != nil {
					died[i] = fmt.Errorf("%w: %v", errWorkerDied, rec)
				} else if !finished {
					died[i] = errWorkerDied
					exited.Store(true)
				}
				<-sem
				wg.Done()
			}()
			fn(i)
			finished = true
		}()
	}
	wg.Wait()
	if exited.Load() {
		runtime.Goexit() // the calling goroutine goes with its worker, as a process that dies does
	}
	return died
}

// restoreOutcome is what one function's worker produced; the coordinator merges them in a fixed order
// after the join, so the result does not depend on which worker finished first.
type restoreOutcome struct {
	aliasName string // set when the function is restored (or was found back)
	unhealthy string // "function: reason" when its restored version failed the check
	warnings  []string
	err       error
}

// restoreAliases puts back, in the pool, every function whose alias serves the new version (each state is
// read from AWS by restoreAlias: aliases still on blue are left alone), validates each one in its own
// worker with the lenient rule (see healthcheck) and merges the outcomes in the order of the report: the
// reverse of the first UPDATE_ALIAS of each function. A failing restore does not stop the others (a restore is
// what the operator wants done); the error that comes back is the first one in report order.
func (r *rollbacker) restoreAliases() error {
	names := slices.Clone(r.view.order)
	slices.Reverse(names)
	out := make([]restoreOutcome, len(names))
	died := boundedEach(r.in.concurrency(), len(names), func(i int) {
		name := names[i]
		al, err := r.restoreAlias(name)
		if err != nil || al == "" {
			out[i].err = err
			return
		}
		out[i].aliasName = al
		out[i].unhealthy, out[i].warnings, out[i].err = r.healthcheck(name, al)
	})
	var errs []error
	for i, o := range out {
		if o.aliasName != "" {
			r.res.Restored = append(r.res.Restored, names[i])
			r.aliasOf[names[i]] = o.aliasName
		}
		if o.unhealthy != "" {
			r.res.Unhealthy = append(r.res.Unhealthy, o.unhealthy)
		}
		r.res.Warnings = append(r.res.Warnings, o.warnings...)
		errs = append(errs, o.err, died[i])
	}
	if len(r.res.Restored) > 0 && r.in.SkipHealthcheck {
		r.warn("the healthcheck was skipped (--skip-healthcheck): the restored aliases were not invoked")
	}
	return joinInOrder(errs)
}

// healthcheck is the INFORMATIVE check of one restored function, run by the worker that restored it. It writes
// no step and moves nothing: the operation still closes ROLLED_BACK once the aliases are back. The check is the
// one configured for the function (RollbackInput.FunctionHealth, as the deploy computes it); a function with
// none is restored and a warning says so; SkipHealthcheck invokes nothing.
//
// The rule is lenient (design 5.3): the version that came back is the OLD one, which may never have answered 2xx
// to this probe (a payload the old code does not understand, a route that did not exist). A non-2xx status or an
// answer that is not an HTTP response is "unverifiable" (a warning); only a crash, a FunctionError or a timeout
// (the invocation failed) is unhealthy.
//
// It uses alias.Controller.Healthcheck (the invocation of the steps without a ledger step) and not
// ValidateService: that is a step, and a failed one blocks the next step of its kind (the engine has no AfterFailed
// there), so with two unhealthy functions only the first would be reported.
func (r *rollbacker) healthcheck(name, aliasName string) (unhealthy string, warnings []string, err error) {
	if r.in.SkipHealthcheck {
		return "", nil, nil // said once by restoreAliases
	}
	h, ok := r.in.FunctionHealth[name]
	if !ok || !h.Enabled {
		return "", []string{"no healthcheck is configured for " + name + ": it was restored without one"}, nil
	}
	if err := r.lease.Guard(); err != nil { // rule 5: right before the call to AWS
		return "", nil, err
	}
	err = r.kit.alias.Healthcheck(r.work, alias.Params{Function: name, Alias: aliasName, Health: h}, aliasName)
	if err == nil {
		return "", nil, nil
	}
	if unverifiable(err) {
		return "", []string{name + ": the restored version could not be verified (" + healthReason(err) + "); the alias is back on the previous version"}, nil
	}
	return name + ": " + healthReason(err), nil, nil
}

// unverifiable says whether a failed healthcheck of the restored version is only a non-2xx answer: the
// invocation worked and no FunctionError was raised, so the function did not crash. It is the same rule the
// executor applies to its own restores (alias.Controller.validateRestored), kept in one place.
func unverifiable(err error) bool {
	var he *alias.HealthcheckError
	return errors.As(err, &he) && he.HTTPRule()
}

// healthReason says why in words that never carry the body of the answer.
func healthReason(err error) string {
	var he *alias.HealthcheckError
	if errors.As(err, &he) {
		if he.Cause != nil {
			return he.Reason + " (" + telemetry.ClassifyError(he.Cause) + ")"
		}
		return he.Reason
	}
	return "invocation failed (" + telemetry.ClassifyError(err) + ")"
}
