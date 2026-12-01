package sim

import (
	"context"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// Mode says which deployer the scenario simulates.
type Mode string

// The deployers.
const (
	Recoverable Mode = "recoverable"
	Legacy      Mode = "legacy"
)

// Scenario is one release: a list of services deployed by CI jobs, at most
// Parallel at a time, each job its own process with its own limiter.
type Scenario struct {
	Name     string
	Mode     Mode
	Strategy Strategy
	Services []Service
	// Parallel is the CI matrix max-parallel (30).
	Parallel int
	// Workers is the function pool of a process: C for the recoverable deploy,
	// --parallel (NumCPU = 4 on the blacksmith-4vcpu runner) for main.
	Workers int
	// NewGate builds the limiter of one process, told how many deploys run in
	// parallel; nil means no limiter.
	NewGate func(parallelDeploys int) Gate
	Policy  engine.Policy
	// HonorRetryAfter is the engine change "wait Retry-After between attempts".
	HonorRetryAfter bool
	ReadAttempts    int
	Timing          Timing
	Legacy          LegacyTiming
	Extras          Extras
	Account         AccountConfig
	// Build is how long a job takes before its deploy starts (runner, checkout,
	// build): (BuildBase + BuildPerFunction * functions) times a log-normal factor
	// with BuildSigma. Zero BuildBase and BuildPerFunction mean no build: every job
	// of the first wave starts its deploy at t=0, the worst case for the quota.
	BuildBase, BuildPerFunction time.Duration
	BuildSigma                  float64
	Seed                        uint64
}

// Result is the outcome of a scenario.
type Result struct {
	Scenario string
	// Makespan is the wall-clock from the start of the release to the end of the
	// last job (build included when Scenario.Build is set).
	Makespan time.Duration
	// Services, FailedServices and FailedFunctionsHint: how many jobs ran and how
	// many ended FAILED.
	Services, FailedServices, Functions int
	// Throttles is how many throttled answers the account sent (all classes).
	Throttles int64
	Account   AccountStats
	// ControlCalls is the control plane calls the account accepted and
	// FloorControl the least time they could take at the quota.
	ControlCalls int64
	FloorControl time.Duration
	// Decreases and MinRate summarize the AIMD limiters (zero without limiter).
	Decreases int64
	Procs     []ProcResult
	Failures  []string
}

// Run simulates the release. Call it inside a synctest bubble.
func Run(ctx context.Context, sc Scenario) Result {
	if sc.Parallel < 1 {
		sc.Parallel = 30
	}
	acct := NewAccount(sc.Account)
	parallel := min(sc.Parallel, len(sc.Services))
	start := time.Now()

	var mu sync.Mutex
	var res Result
	res.Scenario = sc.Name
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, svc := range sc.Services {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if sc.BuildBase > 0 || sc.BuildPerFunction > 0 {
				rng := rand.New(rand.NewPCG(sc.Seed^0x9e3779b9, uint64(i)))
				f := math.Exp(rng.NormFloat64() * sc.BuildSigma)
				d := time.Duration(float64(sc.BuildBase+time.Duration(svc.Functions)*sc.BuildPerFunction) * f)
				_ = sleep(ctx, max(d, time.Minute))
			}
			cfg := ProcessConfig{
				Account: acct, Strategy: sc.Strategy, Workers: sc.Workers, Policy: sc.Policy, HonorRetryAfter: sc.HonorRetryAfter, ReadAttempts: sc.ReadAttempts,
				Timing: sc.Timing, Extras: sc.Extras, Seed: sc.Seed, ID: uint64(i),
			}
			var gate Gate
			if sc.NewGate != nil {
				gate = sc.NewGate(parallel)
				cfg.Gate = gate
			}
			var r ProcResult
			if sc.Mode == Legacy {
				r = RunLegacy(ctx, svc, cfg, sc.Legacy)
			} else {
				r = RunRecoverable(ctx, svc, cfg)
			}
			if l, ok := gate.(*ratelimit.Limiter); ok {
				st := l.Stats()
				r.Limiter = &st
			}
			mu.Lock()
			res.Procs = append(res.Procs, r)
			mu.Unlock()
		}()
	}
	wg.Wait()
	res.Makespan = time.Since(start)
	res.Services = len(sc.Services)
	res.Account = acct.Stats()
	res.Throttles = res.Account.Control.Throttled + res.Account.GetFunction.Throttled + res.Account.GetPolicy.Throttled
	res.ControlCalls = res.Account.Control.Accepted
	res.FloorControl = time.Duration(float64(res.ControlCalls) / sc.Account.Control * float64(time.Second))
	for _, p := range res.Procs {
		res.Functions += p.Service.Functions
		if p.Failed {
			res.FailedServices++
			res.Failures = append(res.Failures, p.Service.Path+": "+p.FailedAt)
		}
		if p.Limiter != nil {
			res.Decreases += p.Limiter.Control.Decreases
		}
	}
	sort.Strings(res.Failures)
	return res
}

// Sample picks n services of all, in a deterministic shuffled order (the order of
// the CI matrix). n >= len(all) returns all of them shuffled.
func Sample(all []Service, n int, seed uint64) []Service {
	out := slices.Clone(all)
	rng := rand.New(rand.NewPCG(seed, 7))
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	if n < len(out) {
		out = out[:n]
	}
	return out
}

// TotalFunctions sums the functions of a release.
func TotalFunctions(svcs []Service) int {
	n := 0
	for _, s := range svcs {
		n += s.Functions
	}
	return n
}
