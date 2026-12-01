package sim

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// Strategy is the rollout strategy of the simulated deploy.
type Strategy string

// The strategies. Gradual of main's legacy deployer (steps 10, 50, 100) is the
// same traffic path as Canary here; only the hold differs (see Legacy).
const (
	Direct Strategy = "direct"
	Canary Strategy = "canary"
	// Progressive is the 5-stage plan of the strict stages (5, 20, 50, 75, 100): four stages after the first move.
	Progressive Strategy = "progressive"
)

// laterStages is how many stage moves follow the first one (each with its hold, GetFunction and UpdateAlias).
func (s Strategy) laterStages() int {
	switch s {
	case Canary:
		return 1
	case Progressive:
		return 4
	}
	return 0
}

// Gate is what a process puts in front of every Lambda call: ratelimit.Limiter
// satisfies it. A nil Gate means no client-side limiting.
type Gate interface {
	Acquire(ctx context.Context, op string) (time.Time, error)
	Report(op string, sent time.Time, err error)
}

var _ Gate = (*ratelimit.Limiter)(nil)

// errFailed is the step FAILED of the engine after its retries ran out (a false
// FAILED: the call was rejected, never applied).
var errFailed = errors.New("sim: step FAILED, retries exhausted")

// lockedRand is a rand shared by the lanes of one process.
type lockedRand struct {
	mu sync.Mutex
	r  *rand.Rand
}

func newRand(seed, id uint64) *lockedRand {
	return &lockedRand{r: rand.New(rand.NewPCG(seed, id))}
}

func (l *lockedRand) Float64() float64 { l.mu.Lock(); defer l.mu.Unlock(); return l.r.Float64() }

// sdkClient is the retry state of one AWS SDK client of the process (a Lambda
// client has its own retry token bucket: 500 tokens, 5 per retry, shared by
// every call of that client).
type sdkClient struct {
	mu     sync.Mutex
	tokens int
}

const (
	sdkQuota       = 500
	sdkRetryCost   = 5
	sdkMaxAttempts = 3
)

func newSDKClient() *sdkClient { return &sdkClient{tokens: sdkQuota} }

func (c *sdkClient) take() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens < sdkRetryCost {
		return false
	}
	c.tokens -= sdkRetryCost
	return true
}

func (c *sdkClient) refund(n int) {
	c.mu.Lock()
	c.tokens = min(sdkQuota, c.tokens+n)
	c.mu.Unlock()
}

// callThrough is one call through the SDK default retryer: up to 3 attempts, a wait of
// rand * 2^(attempt-1) seconds after a throttle (aws-sdk-go-v2 v1.48: throttle base delay 1 s), and the client's retry quota.
// Throttled attempts that are retried hit the account again (they bypass any
// limiter placed outside the client, like the decorator).
func (c *sdkClient) callThrough(ctx context.Context, acct accountCaller, rng *lockedRand, op string) error {
	retried := false
	for attempt := 1; ; attempt++ {
		err := acct.Call(ctx, op)
		if err == nil {
			if retried {
				c.refund(sdkRetryCost)
			} else {
				c.refund(1)
			}
			return nil
		}
		if !ratelimit.IsThrottle(err) || attempt >= sdkMaxAttempts {
			return err
		}
		if !c.take() {
			return fmt.Errorf("retry quota exceeded: %w", err)
		}
		retried = true
		if serr := sleep(ctx, time.Duration(rng.Float64()*float64(int(1)<<(attempt-1))*float64(time.Second))); serr != nil {
			return serr
		}
	}
}

// Timing is the part of a deploy that is not an API call. The values are the
// ones of design.md section 7.1 (assumptions, not measured: the ledger has no
// timestamps), kept in one place so the owner can change them.
type Timing struct {
	Start         time.Duration // S: lease, plan, FUNCTION rows
	CodeSettle    time.Duration // UpdateFunctionCode until Lambda is ready
	ConfigSettle  time.Duration
	PublishSettle time.Duration
	Preflight     time.Duration // one healthcheck invoke
	Validate      time.Duration // VALIDATE_STAGE or the three pings of VALIDATE_SERVICE
	PollEvery     time.Duration // steps/lambda DefaultPollInterval
	LedgerStep    time.Duration // DynamoDB write of INTENT + close
	Close         time.Duration // K fixed part
	ClosePerFn    time.Duration // K per function
	Hold          time.Duration // canary hold, once per service (recoverable) or per interval (legacy)
}

// DefaultTiming returns design.md 7.1.
func DefaultTiming() Timing {
	return Timing{
		Start: 4 * time.Second, CodeSettle: 4 * time.Second, ConfigSettle: 3 * time.Second, PublishSettle: 1500 * time.Millisecond,
		Preflight: time.Second, Validate: 1700 * time.Millisecond, PollEvery: 2 * time.Second, LedgerStep: 60 * time.Millisecond,
		Close: 6 * time.Second, ClosePerFn: 50 * time.Millisecond, Hold: 120 * time.Second,
	}
}

// Extras are the calls the measured profile (one code-only function) does not
// include but real functions do. They are estimates, see RATE-LIMIT.md.
type Extras struct {
	// ConfigChange is the fraction of functions whose configuration changes
	// (UpdateFunctionConfiguration).
	ConfigChange float64
	// Prune is the number of control plane calls of the version prune per
	// function: ListAliases, ListVersionsByFunction and one DeleteFunction.
	Prune int
	// PruneRecoverable is the same for the recoverable deploy: ListAliases (only when
	// something is deleted) and one DeleteFunction; the version list is the one it already
	// has (the deletes patch the cached list).
	PruneRecoverable int
	// Triggers is the fraction of functions with an event source (one
	// ListEventSourceMappings), and Policy the fraction that also reads GetPolicy.
	Triggers, Policy float64
	// Polls adds the settle polls (GetFunction every PollEvery while Lambda is busy).
	Polls bool
}

// DefaultExtras: 30 percent change configuration, one old version pruned per
// deploy, half of the functions have a trigger and a quarter an HTTP permission
// (the api repo: 197 SQS, 184 httpApi and 50 schedule events over 687 functions).
func DefaultExtras() Extras {
	return Extras{ConfigChange: 0.3, Prune: 3, PruneRecoverable: 2, Triggers: 0.5, Policy: 0.25, Polls: true}
}

// NoExtras is exactly the measured profile of internal/recovery/run (one
// function, code only): MeasuredProfile.
func NoExtras() Extras { return Extras{} }

// MeasuredProfile is the number of calls per function of a recoverable deploy of
// one code-only function, MEASURED by running run.Execute against the fake
// Lambda (internal/recovery/run TestRateLimitProfile counts them and fails if
// they drift). GetFunction is its own quota class; every other call is control plane.
func MeasuredProfile(s Strategy) map[string]int {
	p := map[string]int{
		"GetFunction": 13, "GetAlias": 3, "ListVersionsByFunction": 2,
		"GetProvisionedConcurrencyConfig": 1, "GetFunctionEventInvokeConfig": 1,
		"UpdateFunctionCode": 1, "PublishVersion": 1, "UpdateAlias": 1,
	}
	// Each later move starts from the answer of the previous one: no GetAlias, one GetFunction and one UpdateAlias.
	p["GetFunction"] += s.laterStages()
	p["UpdateAlias"] += s.laterStages()
	return p
}

// MeasuredPerDeploy is what a deploy makes ONCE, whatever its number of functions: the permission
// check of the tags (one ListTags on the first function observed).
func MeasuredPerDeploy() map[string]int { return map[string]int{"ListTags": 1} }

// ControlCalls is how many of a profile's calls count against the control plane quota.
func ControlCalls(p map[string]int) int {
	n := 0
	for op, c := range p {
		if ratelimit.ClassOf(op) == ratelimit.ClassControl {
			n += c
		}
	}
	return n
}

// ProcessConfig configures one simulated deploy process.
type ProcessConfig struct {
	Account  *Account
	Strategy Strategy
	// Workers is the number of functions in flight (the pool C of the design, or
	// main's --parallel).
	Workers int
	Gate    Gate
	// Policy is the engine retry policy of a step call (recoverable only).
	Policy engine.Policy
	// HonorRetryAfter makes the engine wait at least Retry-After between attempts
	// (the engine does not do it today; used by the "engine change" variant).
	HonorRetryAfter bool
	// ReadAttempts > 1 moves the retries of the reader client (observe, prune,
	// aliases) out of the SDK (3 attempts that bypass the gate) into the gate
	// loop: single-attempt reads, retried with Policy up to ReadAttempts.
	ReadAttempts int
	Timing       Timing
	Extras       Extras
	Seed, ID     uint64
}

// ProcResult is what one process did.
type ProcResult struct {
	Service   Service
	Start     time.Time
	End       time.Time
	Failed    bool
	FailedAt  string
	Throttled int64 // throttled answers this process received
	Calls     int64 // calls it sent (accepted or not)
	Limiter   *ratelimit.Stats
}

type proc struct {
	cfg ProcessConfig
	rng *lockedRand
	sdk *sdkClient // the reader client (observe, prune, aliases); steps use a single-attempt client

	mu        sync.Mutex
	failed    bool
	failedAt  string
	throttled int64
	calls     int64
}

func (p *proc) fail(where string) {
	p.mu.Lock()
	if !p.failed {
		p.failed, p.failedAt = true, where
	}
	p.mu.Unlock()
}

func (p *proc) hasFailed() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.failed }

func (p *proc) count(err error) {
	p.mu.Lock()
	p.calls++
	if err != nil && ratelimit.IsThrottle(err) {
		p.throttled++
	}
	p.mu.Unlock()
}

// once is one send of op: through the gate, if any, to the account.
func (p *proc) once(ctx context.Context, op string) error {
	var sent time.Time
	if g := p.cfg.Gate; g != nil {
		var err error
		if sent, err = g.Acquire(ctx, op); err != nil {
			return err
		}
	}
	err := p.cfg.Account.Call(ctx, op)
	p.count(err)
	if g := p.cfg.Gate; g != nil {
		g.Report(op, sent, err)
	}
	return err
}

// step is a call inside an engine step: single attempt client, the engine
// retries a throttle with its Policy and, after MaxAttempts, the step is FAILED.
func (p *proc) step(ctx context.Context, op string) error {
	pol := p.cfg.Policy
	pol.Rand = p.rng.Float64
	for attempt := 1; ; attempt++ {
		err := p.once(ctx, op)
		if err == nil || !ratelimit.IsThrottle(err) {
			return err
		}
		if attempt >= pol.MaxAttempts && pol.MaxAttempts > 0 || attempt >= engine.DefaultMaxAttempts && pol.MaxAttempts == 0 {
			return fmt.Errorf("%w: %s: %w", errFailed, op, err)
		}
		d := pol.Delay(attempt)
		if p.cfg.HonorRetryAfter {
			if ra, ok := ratelimit.RetryAfter(err); ok {
				d = max(d, ra)
			}
		}
		if serr := sleep(ctx, d); serr != nil {
			return serr
		}
	}
}

// read is a call of the reader client (observe, aliases, prune): the gate first,
// then the SDK's own retries, which the gate does not see.
func (p *proc) read(ctx context.Context, op string) error {
	if p.cfg.ReadAttempts > 1 {
		return p.readViaGate(ctx, op)
	}
	var sent time.Time
	if g := p.cfg.Gate; g != nil {
		var err error
		if sent, err = g.Acquire(ctx, op); err != nil {
			return err
		}
	}
	counting := &countingAccount{p: p, a: p.cfg.Account}
	err := p.sdk.callThrough(ctx, counting, p.rng, op)
	if g := p.cfg.Gate; g != nil {
		g.Report(op, sent, err)
	}
	return err
}

// poll is a GetFunction of a settle loop: a throttle is read as "still busy".
func (p *proc) poll(ctx context.Context) error {
	err := p.once(ctx, "GetFunction")
	if err != nil && ratelimit.IsThrottle(err) {
		return nil
	}
	return err
}

// wait spends d of Lambda settle time polling GetFunction every PollEvery.
func (p *proc) wait(ctx context.Context, d time.Duration) error {
	if !p.cfg.Extras.Polls {
		return sleep(ctx, d)
	}
	for left := d; left > 0; {
		step := min(left, p.cfg.Timing.PollEvery)
		if err := sleep(ctx, step); err != nil {
			return err
		}
		left -= step
		if left > 0 {
			if err := p.poll(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// account is the part of Account the SDK model calls; countingAccount tallies the
// attempts of the process, throttled or not.
type accountCaller interface {
	Call(ctx context.Context, op string) error
}

type countingAccount struct {
	p *proc
	a *Account
}

func (c *countingAccount) Call(ctx context.Context, op string) error {
	err := c.a.Call(ctx, op)
	c.p.count(err)
	return err
}

// readViaGate is a read whose retries go through the gate: the SDK retryer is off.
func (p *proc) readViaGate(ctx context.Context, op string) error {
	pol := p.cfg.Policy
	pol.Rand = p.rng.Float64
	for attempt := 1; ; attempt++ {
		err := p.once(ctx, op)
		if err == nil || !ratelimit.IsThrottle(err) {
			return err
		}
		if attempt >= p.cfg.ReadAttempts {
			return fmt.Errorf("%w: %s: %w", errFailed, op, err)
		}
		if serr := sleep(ctx, pol.Delay(attempt)); serr != nil {
			return serr
		}
	}
}
