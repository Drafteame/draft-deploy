package run

import (
	"context"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/readcache"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Reauthorization is the explicit decision to deploy a package that was prepared
// against an older generation (--reauthorize): who and why are recorded in the
// OP by recover.Reauthorize.
type Reauthorization struct {
	Actor  string
	Reason string
}

// Input describes one deploy request.
type Input struct {
	Service, Stage, Account, Region string
	// Alias is the production alias (default "live").
	Alias string
	// StackName is the explicit CloudFormation stack name of the service config,
	// passed to Onboard (empty falls back to <service>-<stage>).
	StackName string
	// PackageHash is the hash of the prepared package.
	PackageHash string
	// RequestID makes the deploy idempotent (--request-id); empty means no
	// idempotency (no REQUEST row).
	RequestID string
	// Owner is the identity of this process in the lease (store.NewOwner).
	Owner store.Owner
	// ReleaseID and RunAttempt are only telemetry.
	ReleaseID string
	// ReleaseVersion (DEPLOY_VERSION), Actor (GITHUB_ACTOR) are telemetry too.
	ReleaseVersion, Actor string
	// Branch and Trigger are recorded in the OP row with the Actor: who has the service live, from which branch and why.
	Branch, Trigger string
	// PreparedBase, when not nil, is the STATE.generation that a `prepare` run by this very invocation read. It replaces the
	// base of the manifest in S3, which keeps the one of the first prepare of the same content.
	PreparedBase *int64
	RunAttempt   int64
	// ReleaseSHA is the GITHUB_SHA of this process (40 or 64 lowercase hex). Run
	// writes it once into Op.ReleaseSHA when it creates the OP, in the same
	// transaction as the reservation (contract-14); it is never modified. Required.
	ReleaseSHA string
	// Reauthorize is set by --reauthorize.
	Reauthorize *Reauthorization
	// Reonboard (--reonboard) lets the deploy of an EXITED service (DEV-964) onboard it again first: a new
	// photo of AWS as baseline, generation exitedGeneration+1. Without it an exited service is refused.
	Reonboard bool
	// IAM is the managed role of the service; nil when there is none.
	IAM             *IAMDesired
	AllowIAMRemoval bool
	IAMReason       string
	// IAMActor signs the reason in the OP (a hash or a role, never a name or an email): recover.CancelActorFromEnv.
	IAMActor telemetry.Actor
	// RouteRemovalReason and RouteRemovalActor are --allow-route-removal --reason and who ran it (a hash or a role). They go
	// into the OP, in the write that moves it to RUNNING, when the reimport removes routes (HTTPAPI.Desired.RoutesToRemove).
	RouteRemovalReason string
	RouteRemovalActor  telemetry.Actor
	// Secrets is the `secrets` block of the service, read and decrypted by the caller before anything is written; nil
	// when the service declares none. It makes the SYNC_SECRETS step and the deletion of the keys that left the file.
	Secrets *SecretsDesired
	// HTTPAPI is the compiled HTTP API of the service; nil when it has none (the
	// RECONCILE_HTTP_API step is then left out of the plan).
	HTTPAPI *httpapisteps.ReconcileInput
	// Strategy and Health configure the alias rollout (X6 Params).
	Strategy deployer.RolloutStrategy
	Health   alias.Health
	// FunctionHealth overrides Health for a function key: the healthcheck depends
	// on the handler (payload, HTTP status required, whether it is supported at
	// all), so the caller computes it per function.
	FunctionHealth map[string]alias.Health
	// Rollout is the blue/green policy (steps, windows, thresholds); the zero value
	// is deployer.DefaultRolloutConfig(). Execute walks the same Steps X6 does.
	Rollout deployer.RolloutConfig
	// KeepVersions is how many recent versions X9 keeps per function; 0 or less
	// turns pruning off (the CLI default is 5).
	KeepVersions int
	// Concurrency is the size of the worker pool of the executor (1 to MaxConcurrency). 0 and 1 run the steps
	// one at a time in plan order (the serial executor); the CLI fills in DefaultConcurrency.
	Concurrency int
	// Resolved is the effective rollout (package strategy: flags, service.pkl, defaults of the stage). When set, the
	// parallel executor builds the strategy.Plan from it and the persisted traffic classes and runs what the plan says
	// (shared hold and window, ping spacing, degrade to direct); nil keeps the per-function Strategy and Rollout above.
	Resolved *strategy.Rollout
}

// Concurrency limits (contract-15): default of the CLI, and the hard maximum.
const (
	DefaultConcurrency = 10
	MaxConcurrency     = 25
)

// concurrency is the pool size in force (at least 1).
func (in Input) concurrency() int { return max(in.Concurrency, 1) }

// observeWorkers is how many functions an observation reads at once: the pool of the run when it runs in parallel
// (Concurrency above 1: the plan's, the close's and the verify observations all read through the limiter clients),
// else the default of the observer.
func (in Input) observeWorkers() int {
	if in.Concurrency > 1 {
		return in.Concurrency
	}
	return 0
}

// healthFor is the healthcheck of one function key.
func (in Input) healthFor(key string) alias.Health {
	if h, ok := in.FunctionHealth[key]; ok {
		return h
	}
	return in.Health
}

// rolloutPolicy is the policy in force (the default when none was given).
func (in Input) rolloutPolicy() deployer.RolloutConfig {
	if len(in.Rollout.Steps) == 0 {
		return deployer.DefaultRolloutConfig()
	}
	return in.Rollout
}

func (in Input) validate() error {
	switch {
	case in.Service == "" || in.Stage == "" || in.Account == "" || in.Region == "":
		return fmt.Errorf("%w: service, stage, account and region are required", ErrInvalidInput)
	case in.PackageHash == "":
		return fmt.Errorf("%w: a package hash is required", ErrInvalidInput)
	case in.Owner.Name == "" || in.Owner.RunID == "":
		return fmt.Errorf("%w: a lease owner is required (store.NewOwner)", ErrInvalidInput)
	case store.ValidateReleaseSHA(in.ReleaseSHA) != nil:
		return fmt.Errorf("%w: a release SHA is required (GITHUB_SHA: 40 or 64 lowercase hex characters)", ErrInvalidInput)
	case in.Concurrency < 0 || in.Concurrency > MaxConcurrency:
		return fmt.Errorf("%w: concurrency must be between 1 and %d, got %d", ErrInvalidInput, MaxConcurrency, in.Concurrency)
	case in.Reauthorize != nil && (strings.TrimSpace(in.Reauthorize.Actor) == "" || strings.TrimSpace(in.Reauthorize.Reason) == ""):
		return fmt.Errorf("%w: --reauthorize needs an actor and a reason", ErrInvalidInput)
	}
	return nil
}

// Deps are the collaborators of Run, injectable so tests need no AWS.
type Deps struct {
	Store    *store.Store
	Packages *pkgstore.Store
	// Bucket is the package bucket: Lambda reads the verified ZIPs from it.
	Bucket   string
	Baseline baseline.Baseline
	// CFN is only used when the service has no STATE yet (Onboard).
	CFN     onboardCFN
	Clients Clients
	// Sleep waits between retries and renewals (default: a real, context-aware
	// sleep). The NOW of everything in the run is the Store's clock, so the lease
	// arithmetic and the waits cannot disagree; a test injects a Sleep that
	// advances the clock it gave the Store.
	Sleep func(ctx context.Context, d time.Duration) error
	// RenewSleep is the wait of the lease renewer (default: a real, context-aware
	// sleep). It is separate from Sleep so that a test that moves the virtual clock
	// of the run does not also drive the renewer; the renewer still reads the NOW of
	// the Store, so what is left of the lease is judged on the same clock as the Guard.
	RenewSleep func(ctx context.Context, d time.Duration) error
	// RenewerStarting, when set, is called on the run's own goroutine right before each lease renewer
	// is started (the renewer then runs in a goroutine of its own and may take a while to park in its first
	// wait). A test that drives RenewSleep uses it to know a renewer is coming.
	RenewerStarting func()
	// ResolveEnv replaces, in place, every "ssm:" reference of an environment map
	// with its value (aws.ResolveSSMRefs). Resolved values live in memory only.
	// nil leaves the references, which Classify then refuses.
	ResolveEnv func(ctx context.Context, env map[string]string) error
	// ReadCache is the per-deploy cache of the repeated Lambda reads (readcache). nil
	// makes one; a test that observes on its own gives it the same one.
	ReadCache *readcache.Cache
	// Progress, when set, receives one line per phase end and a line about every 10 functions of publish and traffic swap
	// (the deploy log). Began is when the deploy began, for "live at"; zero: when Run started.
	Progress func(line string)
	Began    time.Time
	// Observe overrides observe.Observe (tests).
	Observe func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error)
}

// Disposition says what Run did with the request.
type Disposition int

// Dispositions.
const (
	// DispositionProceed: a new operation exists, the lease is held and renewed
	// and Plan is ready. G1-B executes it.
	DispositionProceed Disposition = iota + 1
	// DispositionDone: the request had already finished (Op.Status says how:
	// SUCCEEDED, ROLLED_BACK, CANCELLED or ADOPTED, which are not all success).
	// Nothing was deployed; there is no lease.
	DispositionDone
	// DispositionResume: an open operation exists and nobody holds it. Resuming
	// belongs to takeover/resume (R2/R3); Run took nothing.
	DispositionResume
	// DispositionFailed: the request belongs to an operation that ended FAILED (no
	// traffic changed, the service was released without a new generation). Nothing is
	// deployed, no lease is taken and no operation is created: the request id must be
	// new to try again. Session.Op carries FailReason and FailedStep.
	DispositionFailed
	// DispositionNoop: the package is the one that is already live and there was nothing to
	// change. The OP is NOOP (final), the lease is released and the generation did not move.
	DispositionNoop
)

// Session is the result of Run and the interface to G1-B.
type Session struct {
	Disposition Disposition
	// Ctx is the WORK context: it carries the deploy span and it is canceled
	// (context.Cause says why) when the lease is lost or cannot be renewed, before
	// it expires. Every AWS call must use it.
	Ctx context.Context
	// Op is the OP row (PENDING after Run); Resolution says how the request was
	// resolved.
	Op         model.Op
	Resolution store.RequestResolution
	PK         string
	// Lease, Kit and Plan are set only for DispositionProceed.
	Lease    *store.Lease
	Kit      *Kit
	Plan     *Plan
	State    model.State // STATE as read before the reservation
	Manifest model.Manifest
	Package  *pkgstore.VerifiedPackage
	// Baseline is the snapshot of the last good state; Observed is AWS now (with
	// env values in memory: do not persist it).
	Baseline model.Snapshot
	Observed model.Snapshot

	// metadata is what the plan decided about the release metadata of each function (by key); planWarnings are the
	// fallbacks it took, which the executor reports with its own warnings.
	metadata     map[string]MetadataDecision
	planWarnings []string

	cancel context.CancelCauseFunc
	endRun func(error)
	// interrupted is set when the run ended at a clean cut after a stop from outside (yieldOnInterrupt): its deploy span is not an error.
	interrupted atomic.Bool
	renewer     *renewer
	once        sync.Once
	r           *runner // what Execute needs from Run (Deps, Input, clock)
}

// guardCall is engine.GuardCall of the session's engine, for the steps that build their specs
// (the plan) before the Kit exists and mutate again after a wait.
func (s *Session) guardCall() error {
	if s.Kit == nil || s.Kit.Engine == nil {
		return errors.New("run: no engine to guard a step with")
	}
	return s.Kit.Engine.GuardCall()
}

// Finish stops the renewal, cancels the work context and ends deploy. It
// does NOT release the lease nor change the OP: that is the close of G1-B (or a
// block). Call it exactly once when the run ends; it is idempotent.
func (s *Session) Finish(err error) {
	s.once.Do(func() {
		if s.renewer != nil {
			s.renewer.Stop()
		}
		if s.cancel != nil {
			s.cancel(context.Canceled)
		}
		if s.endRun != nil {
			if s.interrupted.Load() {
				err = nil // a tidy cancel is not a failure: no error status, deploy.outcome=interrupted says what happened
			}
			s.endRun(err)
		}
	})
}

// Waits while the observation is not stable.
const (
	stableTries = 5
	stableWait  = 10 * time.Second
	// observeThrottleTries rounds of a whole observation when its reads end throttled, observeThrottleWait apart.
	observeThrottleTries = 6
	observeThrottleWait  = 30 * time.Second
)

// Run executes G1-A: see the package documentation. On error nothing is left
// running (the renewal is stopped, the span ended) and the returned error is one
// of the typed errors of this package or of planner/recover.
func Run(ctx context.Context, d Deps, in Input) (sess *Session, err error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	if d.Store == nil || d.Packages == nil || d.Baseline == nil || d.Bucket == "" {
		return nil, fmt.Errorf("%w: store, package store, baseline and bucket are required", ErrInvalidInput)
	}
	if in.Alias == "" {
		in.Alias = "live"
	}
	clk := storeClock{s: d.Store, sleep: d.Sleep}
	pk := model.PartitionKey(in.Account, in.Region, in.Service, in.Stage)
	hash := store.RequestHash(in.RequestID)
	expected := d.Packages.URI(pkgstore.ManifestKey(in.Service, in.Stage, in.PackageHash))

	// 1. The idempotent request. Before the span so the run can link to the first
	// run of the operation (Op.TraceParent).
	res := store.RequestResolution{Class: store.RequestNew, Hash: hash}
	if hash != "" {
		if res, err = d.Store.ResolveRequest(ctx, pk, hash, store.WithExpectedPackage(expected)); err != nil {
			return nil, fmt.Errorf("run: resolve request: %w", err)
		}
	}
	rctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{
		Command: telemetry.CommandDeploy, Service: in.Service, Stage: in.Stage, ReleaseID: in.ReleaseID, RunAttempt: in.RunAttempt, Strategy: strategyLabel(in.Strategy),
		ReleaseVersion: in.ReleaseVersion, Actor: in.Actor, AccountID: in.Account,
		RequestHash: hash, Resolution: resolutionOf(res.Class), OpID: res.OperationID, OpKind: model.OpKindDeploy, Direction: model.DirectionForward,
	}, res.Op.TraceParent)
	wctx, cancel := context.WithCancelCause(rctx)
	d = d.withReadCache() // one read cache per deploy (see readcache)
	r := &runner{clk: clk, d: d, in: in, pk: pk, hash: hash, expected: expected, ctx: wctx, rctx: rctx, cancel: cancel}
	defer func() {
		if err != nil {
			telemetry.FinishRun(rctx, outcomeOf(err))
			annotateOutcome(rctx, err, reportOfError(err, nil, ""), in)
			if r.renewer != nil {
				r.renewer.Stop()
			}
			cancel(err)
			endRun(err)
		}
	}()
	r.prog = newProgress(r)
	s := &Session{Ctx: wctx, PK: pk, Resolution: res, cancel: cancel, endRun: endRun, r: r}

	switch res.Class {
	case store.RequestDone:
		telemetry.FinishRun(rctx, doneOutcome(res.Op))
		s.Disposition, s.Op = DispositionDone, res.Op
		return s, nil
	case store.RequestInProgress:
		return nil, &BusyError{OpID: res.OperationID, RunID: res.RunID, LeaseExpiresAt: res.LeaseExpiresAt}
	case store.RequestPackageMismatch:
		return nil, &PackageMismatchError{OpID: res.OperationID, Existing: res.Op.PackageRef, Expected: expected}
	case store.RequestResume:
		s.Disposition, s.Op, s.State = DispositionResume, res.Op, res.State
		return s, nil
	case store.RequestFailed:
		telemetry.FinishRun(rctx, telemetry.RunResult{Outcome: telemetry.OutcomeFailed})
		s.Disposition, s.Op = DispositionFailed, res.Op
		return s, nil
	case store.RequestNew, store.RequestOrphan:
		// proceed below: the only classes that start (or finish creating) an operation
	default:
		// A class this code does not know must never fall through to a deploy.
		return nil, fmt.Errorf("%w: the request resolved to an unknown class %d", ErrInvalidInput, res.Class)
	}
	if err := checkProceedClass(res.Class); err != nil {
		return nil, err
	}
	if err := r.proceed(s); err != nil {
		return nil, err
	}
	s.renewer = r.renewer
	return s, nil
}

// checkProceedClass: only a new request, or an orphan one (its operation is created
// now), starts an operation. Any other class (one this code does not know included)
// must never reach the deploy.
func checkProceedClass(c store.RequestClass) error {
	if c == store.RequestNew || c == store.RequestOrphan {
		return nil
	}
	return fmt.Errorf("%w: the request resolved to class %d, which does not start an operation", ErrInvalidInput, c)
}

// runner carries the state of one Run.
type runner struct {
	// finalizing: the observation is the final one of the close (observeFinal), for the limiter's phase.
	finalizing bool

	clk      engine.Clock
	d        Deps
	in       Input
	pk, hash string
	expected string
	ctx      context.Context // work context
	rctx     context.Context // run span context
	cancel   context.CancelCauseFunc
	renewer  *renewer
	lease    *store.Lease
	opID     string
	// tagsChecked: the permission to read tags was verified in this run (see checkTagsVisible).
	tagsChecked bool
	prog        *progress
}

func (r *runner) proceed(s *Session) error {
	d, in := r.d, r.in
	// 2. Verify the package.
	pkg, err := d.Packages.Verify(r.ctx, in.Service, in.Stage, in.Account, in.Region, in.PackageHash)
	if err != nil {
		return &PackageError{Reason: packageReason(err), Cause: err}
	}
	if in.PreparedBase != nil && pkg.Manifest.BaseGeneration != nil {
		// A package of the same content that an earlier run prepared at an older generation: this invocation prepared it
		// just now, so it is as fresh as that read. A deploy that closes between that read and the reservation is still stale.
		pkg.Manifest.BaseGeneration = in.PreparedBase
	}
	s.Package, s.Manifest = pkg, pkg.Manifest
	r.prog.sub("verify")

	// 3. Onboard when STATE is missing (before acquiring).
	state, err := d.Store.GetState(r.ctx, r.pk)
	onboardGen := model.OnboardGeneration
	exited := errors.Is(err, store.ErrServiceExited)
	if exited {
		if !in.Reonboard {
			return err
		}
		onboardGen = state.ExitedGeneration + 1
	}
	if errors.Is(err, store.ErrNotFound) || exited {
		if pkg.Manifest.Scope != "" {
			// The onboarding would write a baseline of one function, and the next whole-service
			// deploy would read every other function as new.
			return fmt.Errorf("%w: --function needs a service that is already onboarded: deploy the whole service first", ErrInvalidInput)
		}
		// Before ANY effect (the onboarding writes STATE and a baseline): a package
		// prepared against another generation than the one the onboarding leaves
		// must stop here.
		if base, fromManifest := planner.ManifestBase(pkg.Manifest, onboardGen); fromManifest {
			if gerr := planner.CheckGeneration(base, onboardGen); gerr != nil {
				return gerr
			}
		}
		if d.CFN == nil || d.Clients.Lambda == nil {
			return fmt.Errorf("%w: the service has no STATE and the onboarding needs CloudFormation and Lambda clients", ErrInvalidInput)
		}
		if _, err = Onboard(r.ctx, OnboardDeps{Store: d.Store, Lambda: d.Clients.Lambda, CFN: d.CFN, Baseline: d.Baseline}, OnboardInput{
			PK: r.pk, Service: in.Service, Stage: in.Stage, StackName: in.StackName, Alias: in.Alias,
			Functions: targetsFor(pkg.Manifest, nil), Owner: in.Owner.Name, RunID: in.Owner.RunID,
			ReleaseSHA: in.ReleaseSHA,
		}); err != nil {
			return err
		}
		state, err = d.Store.GetState(r.ctx, r.pk)
	}
	if err != nil {
		return fmt.Errorf("run: read STATE: %w", err)
	}
	s.State = state

	// 4. Availability first (an interrupted onboarding is BUSY with generation 0
	// and no OP#op-0: it must read as busy, not as a generation integrity error),
	// then the generation rule, before ANY effect.
	switch state.Availability {
	case model.AvailabilityBlocked:
		return r.serviceBlocked(state.ActiveOperationID)
	case model.AvailabilityBusy:
		return &BusyError{OpID: state.ActiveOperationID, RunID: state.LeaseRunID, LeaseExpiresAt: state.LeaseExpiresAt}
	}
	base, gerr := planner.CheckManifestGeneration(pkg.Manifest, state.Generation)
	stale := errors.Is(gerr, planner.ErrStalePackage)
	rerun := false // the package is the one that closed the current generation (see planner.IsRerunOfLastRelease)
	if stale {
		// A re-run of the same package right after its own ROLLED_BACK is not stale:
		// the OP is created at the current generation (see planner.IsRerunOfLastRelease).
		ok, rerr := r.isRerunOfLastRelease(s, base, state.Generation)
		switch {
		case rerr != nil:
			return errors.Join(gerr, fmt.Errorf("run: check whether this is a re-run after a rollback: %w", rerr))
		case ok:
			base, gerr, stale, rerun = state.Generation, nil, false, true
		}
	}
	telemetry.UpdateRun(r.rctx, telemetry.RunInfo{BaseGeneration: base})
	if gerr != nil && !(stale && in.Reauthorize != nil) {
		return gerr
	}

	// 5. Reserve: STATE + OP (+ REQUEST) in one transaction; start the renewal.
	if err := r.acquire(s, state, base); err != nil {
		return err
	}
	s.Lease = r.lease
	r.prog.sub("lease")
	if stale {
		if _, err := recover.Reauthorize(r.ctx, d.Store, recover.ReauthorizeInput{
			PK: r.pk, OpID: r.opID, Actor: in.Reauthorize.Actor, Reason: in.Reauthorize.Reason, Fence: r.lease.Fence(),
		}); err != nil {
			return r.block(model.BlockCheckFailed, err)
		}
	}

	// 6. Observe, drift, classify, plan.
	if err := r.plan(s, state); err != nil {
		return err
	}
	op, err := d.Store.GetOp(r.ctx, r.pk, r.opID)
	if err != nil {
		return fmt.Errorf("run: read OP: %w", err)
	}
	s.Op, s.Disposition = op, DispositionProceed
	telemetry.UpdateRun(r.rctx, telemetry.RunInfo{FunctionsCount: int64(len(s.Plan.Functions)), StepsCount: int64(len(s.Plan.Steps))})
	if rerun && s.Plan.isNoop() {
		return r.closeNoop(s)
	}
	return nil
}

// isNoop: nothing to change. Every function is NOOP and the only step left is the service
// validation that every plan carries (there is no function to validate it on).
func (p *Plan) isNoop() bool {
	for _, f := range p.Functions {
		if f.Class != model.ClassNoop {
			return false
		}
	}
	for _, st := range p.Steps {
		if st.Kind != model.StepValidateService {
			return false
		}
	}
	return true
}

// closeNoop ends the operation of a re-run of the live package whose plan has nothing to
// do: OP NOOP, lease released, generation and baseline untouched (store.CloseNoop). A
// plan with steps is a reconcile and closes a new generation as any deploy does.
func (r *runner) closeNoop(s *Session) error {
	op := s.Op
	if r.renewer != nil {
		r.renewer.Stop() // the close releases the lease
	}
	in := store.NoopInput{PK: r.pk, OpID: r.opID, OpRevision: op.Revision, Fence: r.lease.Fence(), BaseGeneration: op.BaseGeneration, FromStatus: op.Status}
	if _, err := retryWrite(r.ctx, r.clk, func() (store.WriteInfo, error) { return store.WriteInfo{}, r.d.Store.CloseNoop(r.ctx, in) }); err != nil {
		return fmt.Errorf("run: close the operation as NOOP: %w", err)
	}
	op.Status, op.Phase = model.OpNoop, model.PhaseDone
	s.Op, s.Disposition = op, DispositionNoop
	telemetry.FinishRun(r.rctx, telemetry.RunResult{Outcome: telemetry.OutcomeSucceeded})
	return nil
}

// isRerunOfLastRelease reads the OP that closed the service into current and
// applies planner.IsRerunOfLastRelease to it.
func (r *runner) isRerunOfLastRelease(s *Session, base, current int64) (bool, error) {
	if current <= base {
		return false, nil // not behind: no need to read anything
	}
	ops, err := r.d.Store.ListOpsClosedAt(r.ctx, r.pk, current)
	if err != nil || len(ops) != 1 {
		return false, err // more than one closer is a corrupted ledger: stay stale
	}
	return planner.IsRerunOfLastRelease(base, current, &ops[0], r.d.Packages.URI(s.Package.ManifestKey)), nil
}

// acquire writes the reservation. The write is conditional on STATE being
// AVAILABLE at the generation read, so of two simultaneous deploys one wins.
func (r *runner) acquire(s *Session, state model.State, base int64) error {
	d := r.d
	r.opID = "op-" + store.NewExecID()[:16]
	if s.Resolution.Class == store.RequestOrphan {
		r.opID = s.Resolution.OperationID // the request already points here: create its OP
	}
	w, lease, err := d.Store.AcquireWrite(state, r.in.Owner, state.Generation, r.opID)
	if err != nil {
		return err
	}
	op := model.Op{
		Key: model.Key{PK: r.pk, SK: model.OpSK(r.opID)}, Kind: model.OpKindDeploy, Status: model.OpPending, Phase: model.PhaseObserving,
		Direction: model.DirectionForward, Revision: 1, BaseGeneration: base, PackageRef: d.Packages.URI(s.Package.ManifestKey),
		TraceParent: telemetry.TraceParent(r.rctx), ReleaseSHA: r.in.ReleaseSHA, ReleaseVersion: strings.TrimSpace(r.in.ReleaseVersion),
		Actor: strings.TrimSpace(r.in.Actor), Branch: strings.TrimSpace(r.in.Branch), Trigger: strings.TrimSpace(r.in.Trigger),
	}
	writes := []store.Write{w, store.Create(op)}
	if r.hash != "" && s.Resolution.Class == store.RequestNew {
		writes = append(writes, store.CreateRequestWrite(r.pk, r.hash, r.opID))
	}
	actx, end := telemetry.Start(r.ctx, telemetry.SpanLeaseAcquire)
	info, err := retryWrite(actx, r.clk, func() (store.WriteInfo, error) { return d.Store.TransactInfo(actx, writes...) })
	telemetry.Annotate(actx, dbInfo(info, err))
	switch {
	case err == nil:
		telemetry.Annotate(actx, telemetry.LeaseInfo{Outcome: telemetry.LeaseAcquired, Epoch: lease.Epoch})
		end(nil)
	default:
		berr := r.busyOrErr(actx, err, state, s.Manifest)
		end(berr)
		return berr
	}
	r.lease = lease
	r.renewer = startRenewer(r.ctx, lease, d.renewClock(), r.cancel)
	telemetry.UpdateRun(r.rctx, telemetry.RunInfo{OpID: r.opID, LeaseEpoch: lease.Epoch})
	return nil
}

// busyOrErr turns a lost reservation into BusyError (someone else holds the
// service, or the same request) and leaves any other error as it is.
func (r *runner) busyOrErr(ctx context.Context, err error, seen model.State, m model.Manifest) error {
	if r.hash != "" {
		if again, rerr := r.d.Store.ResolveRequest(ctx, r.pk, r.hash); rerr == nil && again.Class != store.RequestNew && again.Class != store.RequestOrphan {
			telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseBusy, HolderRunID: again.RunID})
			return &BusyError{OpID: again.OperationID, RunID: again.RunID, LeaseExpiresAt: again.LeaseExpiresAt}
		}
	}
	if cur, ok := store.CurrentState(err); ok && cur.Availability != model.AvailabilityAvailable {
		telemetry.Annotate(ctx, telemetry.LeaseInfo{Outcome: telemetry.LeaseBusy, HolderRunID: cur.LeaseRunID})
		if cur.Availability == model.AvailabilityBlocked {
			return r.serviceBlocked(cur.ActiveOperationID)
		}
		return &BusyError{OpID: cur.ActiveOperationID, RunID: cur.LeaseRunID, LeaseExpiresAt: cur.LeaseExpiresAt}
	}
	if cur, ok := store.CurrentState(err); ok && cur.Availability == model.AvailabilityAvailable && cur.Generation != seen.Generation {
		// Another deploy closed between the read and the reservation. Base is the
		// generation the package was prepared against (not the one a re-run after a
		// rollback may have rebased the OP to).
		base, _ := planner.ManifestBase(m, seen.Generation)
		return &planner.StalePackageError{Base: base, Current: cur.Generation}
	}
	return fmt.Errorf("run: reserve the service: %w", err)
}

// block writes the block (OP and STATE BLOCKED) and returns *BlockedError. If the
// lease is gone the block cannot be written and the original error is returned.
func (r *runner) block(reason model.BlockReason, cause error) error {
	if r.ctx.Err() != nil || errors.Is(cause, context.Canceled) {
		return cause // canceled or lease lost: nothing can be written under the lease
	}
	if berr := recover.Block(r.ctx, r.d.Store, r.lease, recover.BlockInput{OpID: r.opID, Reason: reason, Detail: blockDetailOf(cause)}); berr != nil {
		return errors.Join(cause, fmt.Errorf("run: could not write the block: %w", berr))
	}
	telemetry.Event(r.rctx, telemetry.EventBlocked)
	return &BlockedError{OpID: r.opID, Reason: reason, Cause: cause}
}

// plan observes AWS, checks drift and IAM, classifies and builds the plan.
func (r *runner) plan(s *Session, state model.State) error {
	d, in := r.d, r.in
	doc, err := d.Baseline.Get(r.ctx, in.Service, in.Stage, baseline.Ref{URI: state.BaselineRef, SHA256: state.BaselineSHA256})
	if err == nil && doc.Generation != state.Generation {
		err = fmt.Errorf("%w: the baseline STATE points at is generation %d, STATE is at %d", baseline.ErrIntegrity, doc.Generation, state.Generation)
	}
	if err != nil {
		// A service that is not new must have a baseline: hard error (L3).
		return r.block(model.BlockCheckFailed, fmt.Errorf("baseline of generation %d: %w", state.Generation, err))
	}
	// A --function run sees only its function: the rest of the baseline is not read,
	// compared or observed (no drift gate on it, no DELETE), and is carried at the close.
	doc.Snapshot = scopedBaseline(s.Manifest, doc.Snapshot)
	s.Baseline = doc.Snapshot
	targets := targetsFor(s.Manifest, &doc.Snapshot)

	resolved, err := r.resolved(s.Manifest)
	if err != nil {
		return r.block(model.BlockCheckFailed, err)
	}
	manifest := resolved

	var (
		observed model.Snapshot
		drift    planner.DriftReport
		class    planner.ClassifyResult
		cerr     error
	)
	for try := 1; ; try++ {
		if observed, err = r.observe(targets); err != nil {
			return r.block(model.BlockAWSError, err)
		}
		drift = r.splitLeftovers(planner.DetectDrift(&doc.Snapshot, observed), observed)
		retry := drift.Status == planner.DriftStatusUnstable && len(drift.Terminal) == 0 && !drift.Drifted()
		if !retry && !drift.Drifted() && drift.Status != planner.DriftStatusNotObserved {
			manifest = keepDeployedReleaseMetadata(resolved, observed)
			class, cerr = planner.Classify(planner.ClassifyInput{Manifest: manifest, Snapshot: observed})
			retry = errors.Is(cerr, planner.ErrClassifyPending)
		}
		if !retry || try >= stableTries {
			break
		}
		if err := r.clk.Sleep(r.ctx, stableWait); err != nil {
			return err
		}
		telemetry.ObserveRetry(r.ctx, stableWait)
	}
	r.prog.sub("observe")
	s.Observed = observed
	s.Manifest = keepDeployedReleaseMetadata(s.Manifest, observed)
	_, s.metadata = releaseMetadata(resolved, observed)

	pctx, end := telemetry.Start(r.ctx, telemetry.SpanPlan)
	info := planner.DriftTraceInfo(drift)
	reason, err := r.evaluate(pctx, s, manifest, observed, drift, class, cerr, &info)
	telemetry.Annotate(pctx, info)
	end(err)
	if err != nil {
		return r.block(reason, err)
	}
	r.prog.sub("plan")
	return nil
}

// evaluate decides the plan inside the recovery.plan span. It accumulates the
// counts in info and returns the block reason with the error.
func (r *runner) evaluate(ctx context.Context, s *Session, manifest model.Manifest, observed model.Snapshot,
	drift planner.DriftReport, class planner.ClassifyResult, cerr error, info *telemetry.PlanInfo) (model.BlockReason, error) {
	d, in := r.d, r.in
	if drift.Drifted() {
		telemetry.Event(ctx, telemetry.EventDriftDetected, *info)
		if err := planner.CheckDrift(&s.Baseline, observed); err != nil {
			return model.BlockDrift, err
		}
	}
	if drift.Status != planner.DriftStatusClean {
		return model.BlockCheckFailed, planner.CheckDrift(&s.Baseline, observed)
	}
	if cerr != nil {
		return model.BlockCheckFailed, cerr
	}
	*info = planner.MergeTraceInfo(*info, planner.ClassifyTraceInfo(class))
	classes := make(map[string]string, len(class.Functions))
	for _, f := range class.Functions {
		classes[f.Name] = string(f.Class)
	}
	telemetry.SetFunctionClasses(ctx, classes) // the function spans of the trace carry the class
	telemetry.SetFunctionMeta(ctx, s.withReleaseMetadata(ctx, planner.FunctionMetas(manifest, observed, class), class))

	plan := &Plan{Functions: class.Functions, Drift: drift}
	if in.IAM != nil {
		if d.Clients.IAM == nil {
			return model.BlockCheckFailed, fmt.Errorf("%w: the service has a managed role and no IAM client was given", ErrInvalidInput)
		}
		dec, iinfo, err := checkIAM(ctx, d.Clients.IAM, *in.IAM, in, class)
		*info = planner.MergeTraceInfo(*info, iinfo)
		if err != nil {
			reason := model.BlockUnsupportedChange
			if !isIAMRule(err) {
				reason = model.BlockCheckFailed
			}
			return reason, err
		}
		plan.IAM = dec
	}
	cleared, err := clearedTriggers(ctx, d.Store, r.pk, s.State.Generation, manifest)
	if err != nil {
		return model.BlockAWSError, fmt.Errorf("run: read the ledger of the previous generation: %w", err)
	}
	steps, err := buildPlan(planInput{in: in, d: d, manifest: manifest, pkg: s.Package, observed: observed, cleared: cleared, class: class, rt: &runtime.Steps{Lambda: d.Clients.Lambda, Clock: r.clk, Guard: s.guardCall}})
	if err != nil {
		return model.BlockCheckFailed, err
	}
	if err := requireClients(steps, in, d.Clients); err != nil {
		return model.BlockCheckFailed, err
	}
	plan.Steps, plan.Info = steps, *info
	if err := r.writeFunctions(ctx, class); err != nil {
		return model.BlockAWSError, err
	}
	kit, err := newKit(r.ctx, kitInput{pk: r.pk, opID: r.opID, execID: r.in.Owner.Name, lease: r.lease, store: d.Store, clients: d.Clients, clock: r.clk, observed: observed, rollout: in.rolloutPolicy()})
	if err != nil {
		return model.BlockCheckFailed, err
	}
	s.Kit, s.Plan = kit, plan
	return "", nil
}

func isIAMRule(err error) bool {
	return errors.Is(err, planner.ErrIAMRemoval) || errors.Is(err, planner.ErrIAMReasonRequired) || errors.Is(err, planner.ErrIAMRemovalOnly)
}

// writeFunctions records the classification of each function (OP#<id>#FUNCTION#<fn>)
// under the lease fence, in chunks that fit a transaction.
func (r *runner) writeFunctions(ctx context.Context, class planner.ClassifyResult) error {
	const chunk = 50
	for part := range slices.Chunk(class.Functions, chunk) {
		ws := make([]store.Write, len(part))
		for i, f := range part {
			ws[i] = store.Create(model.FunctionRow{Key: model.Key{PK: r.pk, SK: model.FunctionSK(r.opID, f.Key)}, Classification: f.Class, Revision: 1})
		}
		info, err := retryWrite(ctx, r.clk, func() (store.WriteInfo, error) { return r.lease.TransactInfo(ctx, ws...) })
		telemetry.Annotate(ctx, dbInfo(info, err))
		if err != nil {
			return fmt.Errorf("run: write function rows: %w", err)
		}
	}
	return nil
}

// observe reads AWS (read-only) for the targets.
func (r *runner) observe(targets []observe.Target) (model.Snapshot, error) {
	snap, err := r.observeRaw(targets)
	// A read that still ends in a throttle after the client's own 12 attempts (or its waiting budget)
	// says nothing about AWS state: observe again, a bounded number of times, instead of blocking.
	for try := 1; err != nil && try < observeThrottleTries && telemetry.ClassifyError(err) == telemetry.ClassThrottle; try++ {
		if serr := r.clk.Sleep(r.ctx, observeThrottleWait); serr != nil {
			return snap, serr
		}
		telemetry.ObserveRetry(r.ctx, observeThrottleWait)
		snap, err = r.observeRaw(targets)
	}
	if err != nil {
		return snap, err
	}
	if err := r.checkTagsVisible(snap); err != nil {
		return model.Snapshot{}, err
	}
	return snap, nil
}

func (r *runner) observeRaw(targets []observe.Target) (model.Snapshot, error) {
	ctx := r.prog.observing(r.ctx, len(targets))
	phase := "observe"
	if r.finalizing {
		phase = "finalize"
	}
	ctx = ratelimit.WithPhase(ctx, phase)
	if r.d.Observe != nil {
		return r.d.Observe(ctx, r.in.Alias, targets)
	}
	if r.d.Clients.Lambda == nil {
		return model.Snapshot{}, fmt.Errorf("%w: a Lambda client is required", ErrInvalidInput)
	}
	return observe.ObserveWith(ctx, r.d.Clients.reader(), r.in.Alias, targets, r.in.observeWorkers())
}

// ErrTagsUnreadable: the tags of a function cannot be trusted. The observation reads them from
// GetFunction (its own quota bucket), which OMITS them without an error when the role lacks
// lambda:ListTags, and "no tags" would read as "the deploy must remove them" (or as drift).
var ErrTagsUnreadable = errors.New("run: the tags of a function cannot be read")

// checkTagsVisible makes ONE ListTags per run, on the first function an observation finds (the plan's,
// before anything is written; a run that only creates functions checks at the close), and fails hard
// when it is denied or when it returns tags that GetFunction did not: the role of the deploy needs
// lambda:ListTags. One call per deploy, not per function: the permission is the role's.
func (r *runner) checkTagsVisible(snap model.Snapshot) error {
	if r.tagsChecked {
		return nil
	}
	for _, key := range slices.Sorted(maps.Keys(snap.Functions)) {
		fs := snap.Functions[key]
		if !fs.Exists {
			continue
		}
		arn := "arn:aws:lambda:" + r.in.Region + ":" + r.in.Account + ":function:" + fs.Name
		out, err := r.d.Clients.reader().ListTags(r.ctx, &lambda.ListTagsInput{Resource: aws.String(arn)})
		switch {
		case err != nil && r.ctx.Err() == nil:
			return &observe.Error{Function: fs.Name, Op: "ListTags", Err: fmt.Errorf("%w: ListTags failed (the role of the deploy needs lambda:ListTags; GetFunction omits the tags without it): %w", ErrTagsUnreadable, err)}
		case err != nil:
			return err
		case len(out.Tags) > 0 && len(fs.Tags) == 0:
			return &observe.Error{Function: fs.Name, Op: "ListTags", Err: fmt.Errorf("%w: ListTags returns tags that GetFunction did not (the role of the deploy needs lambda:ListTags)", ErrTagsUnreadable)}
		}
		r.tagsChecked = true
		return nil
	}
	return nil
}

// resolved returns a copy of the manifest whose environment values are resolved
// (ssm: references replaced). The copy lives in memory only.
func (r *runner) resolved(m model.Manifest) (model.Manifest, error) {
	out := m
	out.Functions = make(map[string]model.ManifestFunction, len(m.Functions))
	for k, f := range m.Functions {
		cp := f
		cp.Config = make(map[string]model.ManifestField, len(f.Config))
		for ck, cf := range f.Config {
			cp.Config[ck] = cf
		}
		if _, present, _ := cfgValue(f, planner.ClassifyKeyEnv); present && r.d.ResolveEnv != nil {
			env := cfgMap(f, planner.ClassifyKeyEnv)
			if err := r.d.ResolveEnv(r.ctx, env); err != nil {
				return model.Manifest{}, fmt.Errorf("resolving environment of %s: %w", k, errors.New(telemetry.ClassifyError(err)))
			}
			cp.Config[planner.ClassifyKeyEnv] = model.ManifestField{Action: model.FieldSet, Value: env}
		}
		out.Functions[k] = cp
	}
	return out, nil
}

// packageReason maps a verification failure to its block code (CONTRACTS).
func packageReason(err error) model.BlockReason {
	if errors.Is(err, pkgstore.ErrManifestVersion) {
		return model.BlockIncompatibleExecutor
	}
	return model.BlockArtifactUnavailable
}

func resolutionOf(c store.RequestClass) telemetry.Resolution {
	switch c {
	case store.RequestNew:
		return telemetry.ResolutionNew
	case store.RequestResume:
		return telemetry.ResolutionResume
	case store.RequestDone:
		return telemetry.ResolutionDone
	case store.RequestInProgress:
		return telemetry.ResolutionInProgress
	case store.RequestOrphan:
		return telemetry.ResolutionOrphan
	case store.RequestPackageMismatch:
		return telemetry.ResolutionPackageMismatch
	case store.RequestFailed:
		return telemetry.ResolutionFailed
	}
	return telemetry.ResolutionUnknown
}

func doneOutcome(op model.Op) telemetry.RunResult {
	switch op.Status {
	case model.OpRolledBack:
		return telemetry.RunResult{Outcome: telemetry.OutcomeRolledBack}
	case model.OpCancelled:
		return telemetry.RunResult{Outcome: telemetry.OutcomeCanceled}
	case model.OpFailed:
		return telemetry.RunResult{Outcome: telemetry.OutcomeFailed}
	case model.OpAdopted:
		// The re-run of a deploy that was never applied (an operator adopted what AWS had)
		// is not a successful close. The catalog has no "adopted": canceled is the most
		// honest existing outcome until O0 adds one (request to O0).
		return telemetry.RunResult{Outcome: telemetry.OutcomeCanceled}
	}
	return telemetry.RunResult{Outcome: telemetry.OutcomeSucceeded}
}

// outcomeOf is deploy.outcome of a run that ended in error.
func outcomeOf(err error) telemetry.RunResult {
	var b *BlockedError
	switch {
	case errors.As(err, &b):
		return telemetry.RunResult{Outcome: telemetry.OutcomeBlocked, BlockReason: b.Reason}
	case errors.Is(err, ErrBusy), errors.Is(err, ErrServiceBlocked):
		return telemetry.RunResult{Outcome: telemetry.OutcomeBusy}
	case errors.Is(err, context.Canceled):
		return telemetry.RunResult{Outcome: telemetry.OutcomeCanceled}
	}
	var p *PackageError
	if errors.As(err, &p) {
		return telemetry.RunResult{Outcome: telemetry.OutcomeFailed, BlockReason: p.Reason}
	}
	return telemetry.RunResult{Outcome: telemetry.OutcomeFailed}
}

// dbInfo is the DBInfo of a write. db.own_write implies db.condition_failed.
func dbInfo(info store.WriteInfo, err error) telemetry.DBInfo {
	failed := errors.Is(err, store.ErrConditionFailed) || errors.Is(err, store.ErrTransactionCanceled) || info.OwnReplay
	return telemetry.DBInfo{ConditionFailed: failed, OwnWrite: info.OwnReplay, TransactionItems: int64(info.Items)}
}

// storeClock is the clock of the run: Now is the Store's, Sleep is injectable.
type storeClock struct {
	s     *store.Store
	sleep func(ctx context.Context, d time.Duration) error
}

func (c storeClock) Now() time.Time { return c.s.Now() }

// renewClock is the clock of the lease renewer: Now is the Store's (the lease is
// judged on the clock of the Guard), Sleep is Deps.RenewSleep, never Deps.Sleep.
func (d Deps) renewClock() engine.Clock {
	if d.RenewerStarting != nil {
		d.RenewerStarting()
	}
	return storeClock{s: d.Store, sleep: d.RenewSleep}
}

func (c storeClock) Sleep(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	return engine.RealClock{}.Sleep(ctx, d)
}

// strategyLabel is the rollout strategy as the run reports it: direct or gradual (an unset strategy is gradual).
func strategyLabel(s deployer.RolloutStrategy) string {
	if s == deployer.RolloutStrategyDirect {
		return string(s)
	}
	return string(deployer.RolloutStrategyGradual)
}

// serviceBlocked is the error of a run that finds the service BLOCKED: it names the blocking operation and, when the ledger has them,
// the reason and the detail it recorded (a drift is told as a drift, with the function and the values, not as an open operation).
func (r *runner) serviceBlocked(opID string) *ServiceBlockedError {
	e := &ServiceBlockedError{OpID: opID}
	if opID == "" {
		return e
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), 10*time.Second)
	defer cancel()
	if op, err := r.d.Store.GetOp(ctx, r.pk, opID); err == nil {
		e.Reason, e.Detail = op.BlockReason, op.BlockDetail
	}
	return e
}
