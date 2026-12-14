package sim

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// LegacyTiming is main's legacy deployer (internal/deployer) as it behaves per
// function. The rollout waits come from DefaultRolloutConfig.
type LegacyTiming struct {
	Timing
	// Interval and Bake: rolloutStepInterval and rolloutBakeDuration (3 min each).
	Interval, Bake time.Duration
	// Steps is DefaultRolloutConfig().Steps without the final 100.
	GradualSteps int
}

// DefaultLegacyTiming returns the legacy waits on top of DefaultTiming.
func DefaultLegacyTiming() LegacyTiming {
	return LegacyTiming{Timing: DefaultTiming(), Interval: 3 * time.Minute, Bake: 3 * time.Minute, GradualSteps: 2}
}

// sleepWithBackoff is deployer.sleepWithBackoff: a wait in [1 s, min(2^attempt, 5) s].
func (p *proc) sleepWithBackoff(ctx context.Context, attempt int) error {
	delay := time.Second
	for i := 0; i < attempt && delay < 5*time.Second; i++ {
		delay *= 2
	}
	delay = min(delay, 5*time.Second)
	return sleep(ctx, max(time.Second, time.Duration(p.rng.Float64()*float64(delay))))
}

// legacyPoll is waitForReady: GetFunction until Lambda is ready, with
// sleepWithBackoff between polls; a throttle that survives the SDK retries is
// retried forever.
func (p *proc) legacyPoll(ctx context.Context, ready time.Duration) error {
	deadline := time.Now().Add(ready)
	for attempt := 0; ; attempt++ {
		err := p.read(ctx, "GetFunction")
		switch {
		case err == nil && !time.Now().Before(deadline):
			return nil
		case err == nil || ratelimit.IsThrottle(err):
		default:
			return err
		}
		if serr := p.sleepWithBackoff(ctx, attempt); serr != nil {
			return serr
		}
	}
}

// legacyAliasMove is updateAliasWithRetry: up to 3 outer attempts, each one an
// UpdateAlias through the SDK retryer; after a throttle it reads the alias and
// waits sleepWithBackoff.
func (p *proc) legacyAliasMove(ctx context.Context) error {
	for attempt := 0; attempt < 3; attempt++ {
		err := p.read(ctx, "UpdateAlias")
		if err == nil {
			return nil
		}
		if !ratelimit.IsThrottle(err) {
			return err
		}
		if rerr := p.read(ctx, "GetAlias"); rerr != nil && !ratelimit.IsThrottle(rerr) {
			return rerr
		}
		if attempt+1 < 3 {
			if serr := p.sleepWithBackoff(ctx, attempt); serr != nil {
				return serr
			}
		}
	}
	return fmt.Errorf("updating alias after 3 attempts: throttling")
}

func (p *proc) legacyFunction(ctx context.Context, fn int, lt LegacyTiming) error {
	seq := func(ops ...string) error {
		for _, op := range ops {
			if err := p.read(ctx, op); err != nil {
				return err
			}
		}
		return nil
	}
	// ensureFunction + updateFunction
	if err := seq("GetFunction", "UpdateFunctionCode"); err != nil {
		return err
	}
	if err := p.legacyPoll(ctx, lt.CodeSettle); err != nil {
		return err
	}
	if err := seq("UpdateFunctionConfiguration"); err != nil {
		return err
	}
	if err := p.legacyPoll(ctx, lt.ConfigSettle); err != nil {
		return err
	}
	if err := seq("ListTags"); err != nil {
		return err
	}
	if p.fraction(fn, 4, 0.1) {
		if err := seq("TagResource"); err != nil {
			return err
		}
	}
	// reserved concurrency, prepareAliasResources, deployBlueGreen
	if err := seq("DeleteFunctionConcurrency", "GetAlias", "GetProvisionedConcurrencyConfig", "GetAlias", "PublishVersion"); err != nil {
		return err
	}
	if err := sleep(ctx, lt.Preflight); err != nil {
		return err
	}
	if p.cfg.Strategy == Direct {
		if err := p.legacyAliasMove(ctx); err != nil {
			return err
		}
		if err := sleep(ctx, 3*lt.Preflight); err != nil { // checkAliasHealth(3)
			return err
		}
	} else {
		for range lt.GradualSteps {
			if err := p.legacyAliasMove(ctx); err != nil {
				return err
			}
			if err := sleep(ctx, lt.Interval); err != nil { // waitAndCheck
				return err
			}
		}
		if err := p.legacyAliasMove(ctx); err != nil {
			return err
		}
		if err := sleep(ctx, lt.Bake); err != nil {
			return err
		}
	}
	// finishAliasResources, log retention, prune
	x := p.cfg.Extras
	if p.fraction(fn, 2, x.Triggers) {
		if err := seq("ListEventSourceMappings"); err != nil {
			return err
		}
	}
	if p.fraction(fn, 3, x.Policy) {
		if err := seq("GetPolicy"); err != nil {
			return err
		}
	}
	return seq([]string{"ListAliases", "ListVersionsByFunction", "DeleteFunction"}[:min(x.Prune, 3)]...)
}

// RunLegacy simulates main's deployer for one service: functions deploy in
// parallel (Workers, main's --parallel, default NumCPU of the runner), each one
// serially, with the SDK's default retries and no limiter. A function that
// fails does not stop the others; the service fails if any function does.
func RunLegacy(ctx context.Context, svc Service, cfg ProcessConfig, lt LegacyTiming) ProcResult {
	cfg.Gate = nil
	p := &proc{cfg: cfg, rng: newRand(cfg.Seed, cfg.ID), sdk: newSDKClient()}
	start := time.Now()
	sem := make(chan struct{}, max(1, cfg.Workers))
	var wg sync.WaitGroup
	for fn := range svc.Functions {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := p.legacyFunction(ctx, fn, lt); err != nil {
				p.fail(err.Error())
			}
		}()
	}
	wg.Wait()
	return p.result(svc, start)
}

// LegacyProfile is the control plane calls main makes per code-only function
// without the extras (read from internal/deployer; it is not measured).
func LegacyProfile(s Strategy) map[string]int {
	p := map[string]int{
		"UpdateFunctionCode": 1, "UpdateFunctionConfiguration": 1, "ListTags": 1, "DeleteFunctionConcurrency": 1,
		"GetAlias": 2, "GetProvisionedConcurrencyConfig": 1, "PublishVersion": 1, "UpdateAlias": 1,
	}
	if s != Direct {
		p["UpdateAlias"] = 3
	}
	return p
}
