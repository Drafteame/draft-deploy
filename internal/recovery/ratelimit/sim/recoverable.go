package sim

import (
	"context"
	"sync"
	"time"
)

// observeFn is one observation of a function (observe.Observe). The plan's reads
// everything it needs: 4 control plane reads (GetAlias, the version list, provisioned
// concurrency, async config) and 3 GetFunction ($LATEST with tags and reserved
// concurrency, the published version, the existence check after a missing async config).
// The final one (the close) is fresh where it must be, GetAlias and the GetFunctions, and
// takes the version list and the "no provisioned / no async" answers from the per-deploy
// read cache (readcache): 1 control plane read and the same 3 GetFunction.
func (p *proc) observeFn(ctx context.Context, final bool) error {
	ops := []string{"GetFunction", "GetAlias", "ListVersionsByFunction", "GetFunction", "GetProvisionedConcurrencyConfig", "GetFunctionEventInvokeConfig", "GetFunction"}
	if final {
		ops = []string{"GetFunction", "GetAlias", "GetFunction", "GetFunction"}
	}
	for _, op := range ops {
		if err := p.read(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

func (p *proc) ledger(ctx context.Context) error { return sleep(ctx, p.cfg.Timing.LedgerStep) }

// mutate is an engine step that changes a function and waits until Lambda is
// ready: GetFunction, the call, GetFunction, then the settle polls.
func (p *proc) mutate(ctx context.Context, op string, settle time.Duration) error {
	for _, f := range []func() error{
		func() error { return p.ledger(ctx) },
		func() error { return p.step(ctx, "GetFunction") },
		func() error { return p.step(ctx, op) },
		func() error { return p.step(ctx, "GetFunction") },
		func() error { return p.wait(ctx, settle) },
		func() error { return p.ledger(ctx) },
	} {
		if err := f(); err != nil {
			return err
		}
	}
	return nil
}

// build is the first phase of a function: observe, UPDATE_CODE, UPDATE_PUBLISHED_CONFIG
// (when it changes), PUBLISH_VERSION, PREFLIGHT.
func (p *proc) build(ctx context.Context, fn int) error {
	if err := p.observeFn(ctx, false); err != nil {
		return err
	}
	if err := p.mutate(ctx, "UpdateFunctionCode", p.cfg.Timing.CodeSettle); err != nil {
		return err
	}
	if p.fraction(fn, 1, p.cfg.Extras.ConfigChange) {
		if err := p.mutate(ctx, "UpdateFunctionConfiguration", p.cfg.Timing.ConfigSettle); err != nil {
			return err
		}
	}
	if err := p.mutate(ctx, "PublishVersion", p.cfg.Timing.PublishSettle); err != nil {
		return err
	}
	return sleep(ctx, p.cfg.Timing.Preflight) // PREFLIGHT: Invoke, data plane
}

// move is one UPDATE_ALIAS step (GetAlias and GetFunction of the version, then the move).
// The Baseline of the alias reads nothing: it takes the alias the plan observed.
func (p *proc) move(ctx context.Context, first bool) error {
	if err := p.ledger(ctx); err != nil {
		return err
	}
	if first {
		if err := p.step(ctx, "GetAlias"); err != nil {
			return err
		}
	}
	if first {
		if err := p.step(ctx, "GetFunction"); err != nil {
			return err
		}
	}
	if err := p.step(ctx, "UpdateAlias"); err != nil {
		return err
	}
	return p.ledger(ctx)
}

// settleReads are the other reads around the alias move: the one version list after the
// publish (the prune's; the one before it came from the plan's observation, through the
// read cache) and two GetFunction (published version reads).
func (p *proc) settleReads(ctx context.Context) error {
	for _, op := range []string{"ListVersionsByFunction", "GetFunction", "GetFunction"} {
		if err := p.read(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

// closeFn is the last phase of a function: VALIDATE_SERVICE, the final
// observation, the prune and the triggers.
func (p *proc) closeFn(ctx context.Context, fn int) error {
	if err := sleep(ctx, p.cfg.Timing.Validate); err != nil {
		return err
	}
	if err := p.observeFn(ctx, true); err != nil {
		return err
	}
	x := p.cfg.Extras
	for _, op := range []string{"ListAliases", "DeleteFunction"}[:min(x.PruneRecoverable, 2)] {
		if err := p.read(ctx, op); err != nil {
			return err
		}
	}
	if p.fraction(fn, 2, x.Triggers) {
		if err := p.step(ctx, "ListEventSourceMappings"); err != nil {
			return err
		}
	}
	if p.fraction(fn, 3, x.Policy) {
		if err := p.step(ctx, "GetPolicy"); err != nil {
			return err
		}
	}
	return nil
}

// fraction is a deterministic "does this function have it": function fn of the
// service has the feature when its hash falls under the fraction.
func (p *proc) fraction(fn int, salt uint64, frac float64) bool {
	if frac <= 0 {
		return false
	}
	h := (uint64(fn)+1)*2654435761 ^ (p.cfg.ID+1)*40503 ^ salt*97
	return float64(h%1000)/1000 < frac
}

// lanes runs f for every function with at most Workers at a time and waits for
// all of them. After a failure the lanes that have not started do not start
// (fail-fast at step boundaries); the ones running finish their step.
func (p *proc) lanes(ctx context.Context, n int, f func(fn int) error) {
	sem := make(chan struct{}, max(1, p.cfg.Workers))
	var wg sync.WaitGroup
	for fn := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if p.hasFailed() {
				return
			}
			if err := f(fn); err != nil {
				p.fail(err.Error())
			}
		}()
	}
	wg.Wait()
}

// RunRecoverable simulates one recoverable deploy of svc with the lanes of the
// design: build every function (B1), move the aliases (progressive: the first stage,
// then a hold and a move per later stage, ending at 100), then validate, observe and close. Call it inside a
// synctest bubble.
func RunRecoverable(ctx context.Context, svc Service, cfg ProcessConfig) ProcResult {
	p := &proc{cfg: cfg, rng: newRand(cfg.Seed, cfg.ID), sdk: newSDKClient()}
	start := time.Now()
	n := svc.Functions
	t := cfg.Timing
	_ = sleep(ctx, t.Start)

	if n > 0 {
		_ = p.read(ctx, "ListTags") // once per deploy: the role can read tags (run.checkTagsVisible)
	}
	p.lanes(ctx, n, func(fn int) error { return p.build(ctx, fn) })
	if !p.hasFailed() {
		p.lanes(ctx, n, func(fn int) error { return p.move(ctx, true) })
	}
	for range cfg.Strategy.laterStages() {
		if p.hasFailed() {
			break
		}
		_ = sleep(ctx, t.Hold) // B2: one hold and one metrics read for the whole service
		p.lanes(ctx, n, func(fn int) error {
			if err := p.ledger(ctx); err != nil { // VALIDATE_STAGE
				return err
			}
			if err := p.step(ctx, "GetFunction"); err != nil {
				return err
			}
			return p.move(ctx, false)
		})
	}
	if !p.hasFailed() {
		p.lanes(ctx, n, func(fn int) error {
			if err := p.settleReads(ctx); err != nil {
				return err
			}
			return p.closeFn(ctx, fn)
		})
	}
	if !p.hasFailed() {
		_ = sleep(ctx, t.Close+time.Duration(n)*t.ClosePerFn)
	}
	return p.result(svc, start)
}

func (p *proc) result(svc Service, start time.Time) ProcResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := ProcResult{Service: svc, Start: start, End: time.Now(), Failed: p.failed, FailedAt: p.failedAt, Throttled: p.throttled, Calls: p.calls}
	return r
}
