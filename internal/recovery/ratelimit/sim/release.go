package sim

import (
	"context"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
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
	// Background is the fraction of the control plane quota that OTHER callers of the
	// account use during the release (other CI, humans, other tools): 0.2 is 3 req/s of
	// the 15, sent at random (Poisson arrivals) and never retried. They are not the
	// release's calls: the counters of the result leave them out, and the quota floor is
	// computed on what is left of the quota.
	Background float64
	Seed       uint64
}

// unlimitedQuota is the quota above which an account is "no quota": nobody competes for it.
const unlimitedQuota = 1000

// backgroundOp is the call the other callers of the account make (control plane).
const backgroundOp = "ListFunctions"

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
	stopBG, bgDone, bgThrottled := context.CancelFunc(func() {}), make(chan struct{}), new(atomic.Int64)
	if sc.Background > 0 && sc.Account.Control <= unlimitedQuota {
		var bctx context.Context
		bctx, stopBG = context.WithCancel(ctx)
		go background(bctx, acct, sc.Background*sc.Account.Control, sc.Seed, bgThrottled, bgDone)
	} else {
		close(bgDone)
	}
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
	stopBG()
	<-bgDone
	res.Services = len(sc.Services)
	res.Account = acct.Stats()
	res.Throttles = res.Account.Control.Throttled + res.Account.GetFunction.Throttled + res.Account.GetPolicy.Throttled - bgThrottled.Load()
	res.ControlCalls = res.Account.Control.Accepted - acct.Ops()[backgroundOp]
	bg := sc.Background
	if sc.Account.Control > unlimitedQuota {
		bg = 0
	}
	res.FloorControl = time.Duration(float64(res.ControlCalls) / (sc.Account.Control * (1 - bg)) * float64(time.Second))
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

// background sends the calls of the other users of the account at rate req/s with exponential
// gaps until ctx ends, and closes done when the last of them has finished. A throttled one is
// counted and dropped (nobody retries it).
func background(ctx context.Context, acct *Account, rate float64, seed uint64, throttled *atomic.Int64, done chan<- struct{}) {
	rng := rand.New(rand.NewPCG(seed^0xb5ad4ece, 11))
	var wg sync.WaitGroup
	defer func() { wg.Wait(); close(done) }()
	for {
		gap := time.Duration(rng.ExpFloat64() / rate * float64(time.Second))
		if sleep(ctx, gap) != nil {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := acct.Call(context.WithoutCancel(ctx), backgroundOp); err != nil {
				throttled.Add(1)
			}
		}()
	}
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
