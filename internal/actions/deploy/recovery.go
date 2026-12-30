package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/heartbeat"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/resources"
	"github.com/Drafteame/draft-deploy/internal/secrets"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Recovery is the opt-in of the recoverable deploy (Deps.Recovery). The zero value
// of the field is nil and means OFF: DefaultDeps does not define it, so Exec runs
// exactly the deploy it always did. Whoever wires it (cmd/commands/deploy, a test)
// still has to configure BOTH a state table and a package bucket
// (recovery.Resolve(...).Enabled()): without them the hook does nothing, creates
// no client and the deploy goes on untouched.
//
// Where the hook sits in Exec: after the checks that only read (the role
// compatibility, the rollout policy, the HTTP API compilation, the HTTP API preflight:
// a mapping key another API holds refuses the deploy there) and BEFORE the first
// step that changes AWS in the default deploy (the IAM role, the SSM resolution,
// the build, the functions). Nothing before it moved.
type Recovery struct {
	// Flags are the root persistent flags (--state-table, --package-bucket, --request-id).
	Flags recovery.Config
	// Getenv reads the environment (os.Getenv in production).
	Getenv func(string) string
	// NewFactory builds the client factory of the mode from the SDK configuration
	// of the run (the one LoadAWSConfig returned) and the account Exec resolved.
	// It is called only when the mode is enabled; tests count its calls.
	NewFactory func(cfg awssdk.Config, account string) recovery.IdentityClientFactory
	// Package prepares the package of the service and returns its hash. `prepare`
	// compiles and uploads; the deploy of the recoverable mode compiles nothing
	// (it verifies and applies what prepare uploaded). It cannot be called from
	// here (actions/prepare imports this package), so the wiring injects it.
	Package func(ctx context.Context, opts Options, req PackageRequest) (string, error)
	// Deploy runs the recoverable deploy (run.Deploy); tests replace it.
	Deploy func(ctx context.Context, d run.Deps, in run.Input) (run.Report, error)
	// HTTPClient builds the read client of the HTTP API guard (nil: the AWS client); tests replace it.
	HTTPClient func(cfg awssdk.Config, account string) httpapi.APIGatewayV2
	// RouteOwner is the ledger's answer to who declared the live routes (nil: the ledger of the service, see routeOwner).
	// Tests replace it.
	RouteOwner func(recovery.Config, recoveryRun) httpapi.Owner
	// DeferSplitAlias is set by resume: an alias that splits traffic does not stop it in the preflight when the operation it takes
	// over split it itself (a gradual stage the dead process left). run.CheckSplitAliases decides with the ledger, and
	// refuses any other split with the same error the preflight gives.
	DeferSplitAlias bool
	// AdoptDrift adopts what AWS holds when it differs from the baseline
	// (recover.AdoptDrift); tests replace it. It only runs with --adopt-drift.
	AdoptDrift func(ctx context.Context, d recover.AdoptDeps, req recover.AdoptDriftRequest) (recover.AdoptDriftResult, error)
	// Git answers the ordering of commits (--wait-busy); nil runs `git merge-base --is-ancestor` in the checkout. WaitSleep and
	// WaitNow replace the clock of the wait, and Out the place the notice annotations go (stdout); tests inject them.
	// SecretsStore builds the Secrets Manager store of the secrets sync; nil is the production client. Tests inject a fake.
	SecretsStore func(cfg awssdk.Config) secrets.Store
	Git          run.Git
	WaitSleep    func(ctx context.Context, d time.Duration) error
	WaitNow      func() time.Time
	Out          io.Writer
}

// EnvStackName optionally names the CloudFormation stack of the service that Serverless
// deployed, for the safe onboarding of a service that has no STATE yet (S6). Empty
// falls back to <service>-<stage>.
const EnvStackName = "DRAFT_DEPLOY_STACK_NAME"

// PackageRequest is what the package step needs to tell whether this request already
// has a package in the bucket (a re-run must verify and use it, never compile again).
type PackageRequest struct {
	Service, Stage, Account, Region string
	// RequestID is the idempotency id of the deploy (empty: none).
	RequestID string
	// StateTable and Bucket are the recovery settings; Clients are the DynamoDB and
	// S3 clients of the mode.
	StateTable, Bucket string
	Clients            *recovery.Clients
	// Prepared, when not nil, is filled by the hook when it ran `prepare` for this very invocation (it did not reuse the
	// package of an earlier run of the request).
	Prepared *PreparedPackage
}

// PreparedPackage is what a `prepare` that ran for this invocation learned: BaseGeneration is the STATE.generation it read
// seconds ago. The manifest in S3 keeps the base of the FIRST prepare of that content (same code and config, same hash), so
// the deploy takes this one: the package is as fresh as the invocation that built it.
type PreparedPackage struct {
	BaseGeneration *int64
	// Functions is how many function packages (zips) that `prepare` built and uploaded.
	Functions int
}

// ExitError carries the exit code of a recoverable deploy (run.Exit*): CI and the
// result file need to tell "blocked" from "failed" from "rolled back". Exec returns
// it only in recoverable mode; cmd exits with Code.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string { return e.Err.Error() }

// Unwrap exposes the cause.
func (e *ExitError) Unwrap() error { return e.Err }

// resolve is recovery.Resolve for this hook; a nil hook is off.
func (r *Recovery) resolve() (recovery.Config, error) {
	if r == nil {
		return recovery.Config{}, nil
	}
	return recovery.Resolve(r.Flags, r.env)
}

func (r *Recovery) env(key string) string {
	if r.Getenv == nil {
		return ""
	}
	return r.Getenv(key)
}

// recoveryRun is what Exec hands to the hook: everything it already resolved.
type recoveryRun struct {
	opts       Options
	cfg        awssdk.Config
	accountID  string
	serviceDir string
	svcCfg     *config.ServiceConfig
	funcs      []string
	policy     *deployer.RolloutConfig
	// rollout is the resolved strategy (zero in tests that build a recoveryRun by hand: then the
	// classic rolloutStrategy(opts.Rollout) applies).
	rollout strategy.Rollout
	httpAPI httpapi.Desired
	// ledger and pk read the steps of the operation for the deploy summary (read-only); set once the store is open.
	ledger *store.Store
	pk     string
	// deferredSplits are the split aliases the preflight left for run.CheckSplitAliases (Recovery.DeferSplitAlias).
	deferredSplits []deployer.RoleCompatibilityError
	// observed is where the preflight found each function, for the outcomes that tell the state of an open operation.
	observed []outcome.Function
}

// exec is the recoverable deploy. The requirements of run.Input come first and in
// this order, before anything is compiled or any client is made: the owner of the
// lease (GITHUB_RUN_ID and GITHUB_RUN_ATTEMPT), the request id, the per function
// healthchecks (of the selected function only with --function: rr.funcs), and then `prepare`, whose package hash is the last input.
func (r *Recovery) exec(ctx context.Context, rcfg recovery.Config, rr recoveryRun) error {
	began := time.Now()
	// The heartbeat keeps the log from going silent for long while the deploy compiles, uploads, waits or moves aliases.
	defer heartbeat.Start(ctx)()
	owner, attempt, err := r.owner()
	if err != nil {
		return err
	}
	adoptArgs, err := r.adoptDriftArgs(rr.opts)
	if err != nil {
		return err
	}
	// Before anything is reserved or adopted: no STATE or OP is written without it.
	if _, err = r.releaseSHA(); err != nil {
		return err
	}
	// The HTTP API guard (read only) runs here, before the first step that writes: STATE and OP, adopted drift, the package,
	// and the aliases of the functions. A resume skips it: the operation it takes over may already have moved aliases, and
	// the guard of the RECONCILE_HTTP_API step still applies with the authorization the OP holds.
	if !r.DeferSplitAlias && rr.httpAPI.Adopted {
		if rr.httpAPI, err = r.checkHTTPAPI(ctx, rcfg, rr); err != nil {
			r.writeOutcome(err, run.Report{ExitCode: run.ExitFailed}, run.Input{Service: rr.svcCfg.Name, Stage: rr.svcCfg.Stage})
			return err
		}
	}
	requestID := recovery.ResolveRequestID(r.Flags, r.env)
	in, err := r.input(ctx, rr, owner, attempt, requestID)
	if err != nil {
		return err
	}
	// Read only, before anything is reserved or any client is made: a failure here leaves no STATE or OP. With --function the
	// secret is only compared (as the classic deploy does): the other functions may still read keys the file no longer has.
	switch {
	case rr.svcCfg.Secrets == nil:
	case rr.opts.Function != "":
		if err := checkSecrets(ctx, r.secretsStore(rr.cfg), awsclient.SSM(rr.cfg), rr.svcCfg, rr.serviceDir); err != nil {
			return fmt.Errorf("checking secrets: %w", err)
		}
	default:
		if in.Secrets, err = secretsPreflight(ctx, r.secretsStore(rr.cfg), awsclient.SSM(rr.cfg), rr.svcCfg, rr.serviceDir); err != nil {
			return err
		}
	}
	if in.AllowIAMRemoval {
		// The reason and the actor go into the OP before the first step when something is removed (iamRemovalReason,
		// iamRemovalActor). The log carries the same actor that is stored: the hash, never the login.
		log.Info(iamRemovalLogLine(in.IAMActor, in.IAMReason))
	}
	if len(rr.httpAPI.RoutesToRemove) > 0 {
		if rr.httpAPI.AllowRouteRemoval {
			log.Info(routeRemovalLogLine(in.RouteRemovalActor, in.RouteRemovalReason, rr.httpAPI.RoutesToRemove))
		} else {
			log.Info(automaticRouteRemovalLogLine(rr.httpAPI.RoutesToRemove, rr.httpAPI.Resolved))
		}
	}
	if r.Package == nil {
		return fmt.Errorf("the recoverable mode needs the package of `prepare`, and none was wired")
	}
	factory := r.NewFactory
	if factory == nil {
		factory = productionFactory
	}
	clients, err := recovery.Activate(ctx, rcfg, factory(rr.cfg, rr.accountID))
	if err != nil {
		return err
	}
	if clients == nil {
		return errors.New("recoverable mode resolved enabled but produced no clients")
	}
	if adoptArgs != nil {
		// BEFORE the package: `prepare` reads STATE.generation, and the adoption moves
		// it (+1), so the package is prepared against the generation the deploy will
		// run at and needs no reauthorization.
		//
		// Consequences (documented decisions): the drift is adopted BEFORE anything is
		// compiled or prepared, so if the build or `prepare` fail afterwards the drift
		// stays adopted, irreversibly, with no deploy; a --adopt-drift with no drift
		// leaves one CANCELLED ADOPT operation row and bumps leaseEpoch by 1 on every
		// deploy; and the adoption is an ADOPT operation of its own, not adoptActor on
		// the deploy's OP (K0 contract-6 imagined the latter).
		if err := r.adoptDrift(ctx, rcfg, rr, clients, in, requestID, *adoptArgs); err != nil {
			return r.adoptFailure(err)
		}
	}
	st, err := store.New(clients.DynamoDB, rcfg.StateTable)
	if err != nil {
		return err
	}
	pk := model.PartitionKey(in.Account, in.Region, in.Service, in.Stage)
	rr.ledger, rr.pk = st, pk
	wait := rr.opts.WaitBusy
	var notes []string // what the ordering rule could not check: they reach the report as warnings
	if wait > 0 {
		rep, early, n := r.beforePackage(ctx, st, pk, in, wait, rr.opts.AllowOlder)
		if early != nil {
			return r.conclude(early.err, rep, in, rr, n)
		}
		notes = n
	}
	var prepared PreparedPackage
	packageStart := time.Now()
	if in.PackageHash, err = r.Package(ctx, rr.opts, PackageRequest{
		Service: in.Service, Stage: in.Stage, Account: in.Account, Region: in.Region, RequestID: requestID,
		StateTable: rcfg.StateTable, Bucket: rcfg.PackageBucket, Clients: clients, Prepared: &prepared,
	}); err != nil {
		return fmt.Errorf("preparing the package: %w", err)
	}
	telemetry.EarlyPhase(ctx, telemetry.SpanPackage, packageStart, time.Now())
	if prepared.Functions > 0 {
		log.Infof("package: %d zips uploaded in %.1fs", prepared.Functions, time.Since(packageStart).Seconds())
	}
	in.PreparedBase = prepared.BaseGeneration
	parallel, err := r.parallelDeploys(rr)
	if err != nil {
		return err
	}
	limiter, err := lambdaclient.LimiterFor(parallel)
	if err != nil {
		return err
	}
	heartbeat.SetWaits(run.QuotaWaits(limiter))
	verifyListener, _ := pkgstore.LogProgress(func(l string) { log.Info(l) })
	deps := run.Deps{
		Store: st, Packages: pkgstore.New(clients.S3, rcfg.PackageBucket).WithProgress(verifyListener), Bucket: rcfg.PackageBucket,
		Baseline: baseline.NewS3(clients.S3, rcfg.PackageBucket), CFN: awsclient.CloudFormation(rr.cfg),
		Clients:  productionClients(rr.cfg, rr.accountID, limiter),
		Progress: func(line string) { log.Info(line) }, Began: began,
		// The references of the environment are resolved in memory, with the same
		// resolver the default deploy uses.
		ResolveEnv: func(ctx context.Context, env map[string]string) error {
			return aws.ResolveSSMRefs(ctx, awsclient.SSM(rr.cfg), env)
		},
	}
	if in.Secrets != nil {
		deps.Clients.Secrets = r.secretsStore(rr.cfg)
	}
	if err := run.CheckSplitAliases(ctx, deps, in, rr.deferredSplits); err != nil {
		return err
	}
	deploy := r.Deploy
	if deploy == nil {
		deploy = run.Deploy
	}
	rep, err := deploy(ctx, deps, in)
	if wait > 0 {
		var n []string
		rep, n, err = r.orderedDeploy(ctx, st, pk, in, wait, rr.opts.AllowOlder, rep, err, func(ctx context.Context, in run.Input) (run.Report, error) {
			return deploy(ctx, deps, in)
		})
		notes = append(notes, n...)
	}
	return r.conclude(err, rep, in, rr, notes)
}

// conclude is the end of every recoverable deploy: the log, the result file, outcome.json and the exit code.
func (r *Recovery) conclude(err error, rep run.Report, in run.Input, rr recoveryRun, notes []string) error {
	rep.Warnings = append(rep.Warnings, notes...)
	if err == nil && len(rr.httpAPI.RoutesToRemove) > 0 {
		// A removed route is not a failure, but it changes what the service serves: the warning reaches outcome.json and the Slack thread.
		rep.Warnings = append(rep.Warnings, routeRemovalWarning(rr.httpAPI, in))
	}
	if rr.svcCfg != nil && rr.opts.Function == "" {
		rep.SkippedFunctions = rr.svcCfg.Skipped
		if len(rep.SkippedFunctions) > 0 {
			log.Infof("recoverable deploy: skipped (disabled for stage %s): %s", in.Stage, strings.Join(rep.SkippedFunctions, ", "))
		}
	}
	for _, m := range rep.Measurements {
		log.Info(m)
	}
	log.Infof("recoverable deploy: result=%s reason=%s operation=%s trace=%s", rep.Result, rep.Reason, rep.OperationID, rep.TraceID)
	for _, w := range rep.Warnings {
		log.Warnf("recoverable deploy: %s", w)
	}
	if werr := run.WriteResultFile(r.env(run.EnvResultFile), rep); werr != nil {
		log.Warnf("recoverable deploy: %v", werr) // the exit code still says how it ended
	}
	rep.Observed = rr.observed
	r.writeOutcome(err, rep, in)
	r.writeSummary(rr, rep, in)
	if rep.SupersededBy != "" {
		title, why, action := outcome.Of(outcome.Superseded, outcome.Facts{Service: in.Service, Stage: in.Stage, LiveSHA: rep.SupersededBy})
		// The annotation (one, with "What to do") is the renderer's, from outcome.json: here only the log.
		log.Infof("%s: %s %s", title, why, action)
	}
	if err == nil && rep.ExitCode == run.ExitOK {
		return nil
	}
	if err == nil {
		err = fmt.Errorf("the deploy ended %s", rep.Result)
	}
	return &ExitError{Code: max(rep.ExitCode, 1), Err: err}
}

// owner builds the lease owner from the CI run (GITHUB_RUN_ID and
// GITHUB_RUN_ATTEMPT): the lease records which run holds the service and takeover
// asks GitHub about exactly that run. Without them (a laptop) the mode refuses.
func (r *Recovery) owner() (store.Owner, int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.env("GITHUB_RUN_ID")), 10, 64)
	if err != nil || id < 1 {
		return store.Owner{}, 0, fmt.Errorf("the recoverable mode runs in CI: GITHUB_RUN_ID is missing or not a number")
	}
	attempt, err := strconv.Atoi(strings.TrimSpace(r.env("GITHUB_RUN_ATTEMPT")))
	if err != nil || attempt < 1 {
		return store.Owner{}, 0, fmt.Errorf("the recoverable mode runs in CI: GITHUB_RUN_ATTEMPT is missing or not a number")
	}
	o, err := store.NewOwner(id, attempt, store.NewExecID())
	return o, int64(attempt), err
}

// releaseSHA reads the commit the operation will record (model.Op.ReleaseSHA, contract-14): the one checked out for the deploy
// (run.CheckoutSHA: DEPLOY_COMMIT, else GITHUB_SHA, which is the commit the workflow was launched from and not the deployed one
// when a run deploys an explicit version). Like the run id and the attempt it is
// required in the recoverable mode: missing, or not 40 lowercase hex characters
// (64 for a SHA-256 repository), the deploy is refused before anything is
// reserved, written or built.
func (r *Recovery) releaseSHA() (string, error) {
	sha := run.CheckoutSHA(r.env)
	if store.ValidateReleaseSHA(sha) != nil {
		return "", fmt.Errorf("the recoverable mode runs in CI: DEPLOY_COMMIT or GITHUB_SHA is missing or not a commit SHA")
	}
	return sha, nil
}

// strategy is the rollout strategy of the run: the resolved one, or the classic override.
func (rr recoveryRun) strategy() deployer.RolloutStrategy {
	if rr.rollout.Strategy != "" {
		return deployer.RolloutStrategy(rr.rollout.Strategy)
	}
	return rolloutStrategy(rr.opts.Rollout)
}

// input assembles the run.Input from what Exec resolved. PackageHash is filled by
// the caller once `prepare` ran.
func (r *Recovery) input(ctx context.Context, rr recoveryRun, owner store.Owner, attempt int64, requestID string) (run.Input, error) {
	svc := rr.svcCfg
	in := run.Input{
		Concurrency: rr.rollout.Concurrency, Resolved: &rr.rollout,
		Service: svc.Name, Stage: svc.Stage, Account: rr.accountID, Region: rr.cfg.Region,
		StackName: r.env(EnvStackName), RequestID: requestID, Owner: owner, ReleaseID: run.CheckoutSHA(r.env), ReleaseVersion: firstEnv(r.env, "DEPLOY_VERSION", "APP_VERSION"), Actor: run.DeployActor(r.env), Branch: run.DeployBranch(r.env), Trigger: run.DeployTrigger(r.env), ReleaseSHA: run.CheckoutSHA(r.env), RunAttempt: attempt, Reonboard: rr.opts.Reonboard,
		Strategy: rr.strategy(), Rollout: *rr.policy, KeepVersions: rr.opts.KeepVersions,
		FunctionHealth: map[string]alias.Health{},
	}
	if rr.opts.Reauthorize {
		actor, reason := strings.TrimSpace(r.env("GITHUB_ACTOR")), strings.TrimSpace(rr.opts.ReauthorizeReason)
		if actor == "" || reason == "" {
			return run.Input{}, fmt.Errorf("--reauthorize needs --reauthorize-reason and the actor of the CI run (GITHUB_ACTOR)")
		}
		in.Reauthorize = &run.Reauthorization{Actor: actor, Reason: reason}
	} else if strings.TrimSpace(rr.opts.ReauthorizeReason) != "" {
		return run.Input{}, fmt.Errorf("--reauthorize-reason needs --reauthorize")
	}
	if rr.opts.AllowRouteRemoval {
		// applyRouteRemoval validated the flags in Exec; the reason and the actor go into the OP before the first step when the
		// reimport removes routes (routeRemovalAudit).
		in.RouteRemovalReason = strings.TrimSpace(rr.opts.AdoptReason)
		in.RouteRemovalActor = recover.CancelActorFromEnv(r.env)
	}
	if rr.opts.AllowIAMRemoval {
		reason, err := iamRemovalReason(rr.opts)
		if err != nil {
			return run.Input{}, err
		}
		in.AllowIAMRemoval, in.IAMReason = true, reason
		in.IAMActor = recover.CancelActorFromEnv(r.env)
	}
	for _, key := range rr.funcs {
		resolved, err := svc.ResolveFunction(key)
		if err != nil {
			return run.Input{}, err
		}
		if in.Alias == "" {
			in.Alias = resolved.Alias
		} else if in.Alias != resolved.Alias {
			return run.Input{}, fmt.Errorf("the recoverable mode needs one alias per service: %q and %q", in.Alias, resolved.Alias)
		}
		h, err := functionHealth(rr.serviceDir, key, resolved, in.Strategy)
		if err != nil {
			return run.Input{}, fmt.Errorf("[%s] %w", key, err)
		}
		// In prod (and any strict stage) every function needs a healthcheck, even with `direct`
		// (the final pings are the only judge there). dev and feature keep today's rule: only
		// gradual needs it (validateHealthPolicy). allowUnsafeDeploy is the same exception.
		if strategy.IsStrict(svc.Stage) && !h.Enabled && !resolved.AllowUnsafeDeploy {
			return run.Input{}, fmt.Errorf("[%s] stage %q requires a healthcheck for every function; set allowUnsafeDeploy: true to acknowledge an exception", key, svc.Stage)
		}
		in.FunctionHealth[key] = h
	}
	if svc.Resources != nil && svc.Resources.Role != nil {
		role := svc.Resources.Role
		in.IAM = &run.IAMDesired{Service: svc.Name, Stage: svc.Stage, Role: role.Resource, Trust: role.TrustServices, Policies: selectedPolicies(svc)}
	}
	if in.AllowIAMRemoval && (in.IAM == nil || in.IAM.Role.Ref != "") {
		// Without a managed role the IAM rule never runs, and a deploy with the flag would
		// be an ordinary deploy that is not restricted to removals.
		return run.Input{}, fmt.Errorf("--allow-iam-removal needs a service with a managed IAM role (a role referenced by ARN is not managed by draft-deploy)")
	}
	if svc.HTTPAPI != nil || len(rr.httpAPI.Routes) > 0 {
		revision, err := gitRevision(ctx, rr.serviceDir)
		if err != nil {
			return run.Input{}, fmt.Errorf("resolving HTTP API revision: %w", err)
		}
		in.HTTPAPI = &httpapisteps.ReconcileInput{Desired: rr.httpAPI, Revision: revision, Origin: httpapi.Origin{Branch: run.DeployBranch(r.env), Trigger: run.DeployTrigger(r.env)}}
	}
	return in, nil
}

// checkHTTPAPI is the read-only preflight of an adopted HTTP API (httpapi.Preflight: Observe and the reimport guard).
// The ledger is asked only when a live route would be dropped (httpapi.Preflight). Only reads happen before the first
// write of the deploy, and a state the common preflight already checked is taken as it is.
func (r *Recovery) checkHTTPAPI(ctx context.Context, rcfg recovery.Config, rr recoveryRun) (httpapi.Desired, error) {
	if rr.httpAPI.Preflighted {
		// The preflight of the deploy already checked this state, and asked the ledger if it had to: it is not repeated.
		return rr.httpAPI, nil
	}
	if !rr.httpAPI.AllowRouteRemoval && rr.httpAPI.Owner == nil {
		rr.httpAPI.Owner = r.routeOwner(rcfg, rr)
	}
	var client httpapi.APIGatewayV2
	if r.HTTPClient != nil {
		client = r.HTTPClient(rr.cfg, rr.accountID)
	} else {
		client = httpapi.NewAWSClientWithLambda(rr.cfg, rr.accountID, lambdaclient.ClassicLambda(rr.cfg, nil))
	}
	desired, err := httpapi.Preflight(ctx, client, rr.httpAPI)
	if err != nil {
		return rr.httpAPI, fmt.Errorf("preflighting HTTP API: %w", err)
	}
	return desired, nil
}

// functionHealth is the healthcheck of one function, computed exactly as the
// default deploy does (deployFunction): from the handler's imports and events.
func functionHealth(serviceDir, key string, resolved config.ResolvedFunction, strategy deployer.RolloutStrategy) (alias.Health, error) {
	sourceDir, err := config.ResolveSourceDir(serviceDir, key, resolved.SourceDir)
	if err != nil {
		return alias.Health{}, err
	}
	imports := handlerImports(sourceDir, deployer.GoArch(resolved.Architecture), resolved.BuildTags)
	engineHandler := usesFramev2Engine(imports)
	enabled := healthSupported(resolved.Events, engineHandler, usesHealthDecorator(imports))
	if err := validateHealthPolicy(strategy, enabled, resolved.AllowUnsafeDeploy); err != nil {
		return alias.Health{}, err
	}
	return alias.Health{Enabled: enabled, Payload: deployer.BuildHealthPayload(resolved.Events, engineHandler), RequireHTTPStatus: hasHTTPEvent(resolved.Events)}, nil
}

// identityFactory is the production factory: the clients come from the one
// aws.Config of the run, and the identity is the account Exec already resolved.
type identityFactory struct {
	recovery.ClientFactory
	account, region string
}

func (f identityFactory) Identity(context.Context) (string, string, error) {
	return f.account, f.region, nil
}

func productionFactory(cfg awssdk.Config, account string) recovery.IdentityClientFactory {
	return identityFactory{ClientFactory: recovery.NewClientFactory(cfg), account: account, region: cfg.Region}
}

// parallelDeploys is how many deploys of the release share the account quota: --parallel-deploys,
// else DRAFT_DEPLOY_PARALLEL_DEPLOYS, else rollout.parallelDeploys of service.pkl, else 1 (a deploy
// of one service). A value that is not a positive integer is refused before anything is made.
func (r *Recovery) parallelDeploys(rr recoveryRun) (int, error) {
	if rr.opts.ParallelDeploys < 0 {
		return 0, fmt.Errorf("--parallel-deploys must be a positive integer, got %d", rr.opts.ParallelDeploys)
	}
	if rr.opts.ParallelDeploys > 0 {
		return rr.opts.ParallelDeploys, nil
	}
	if r.env(ratelimit.ParallelDeploysEnv) != "" {
		return ratelimit.ParallelDeploysFromEnv(r.env)
	}
	if rr.svcCfg != nil && rr.svcCfg.Rollout != nil && rr.svcCfg.Rollout.ParallelDeploys > 0 {
		return rr.svcCfg.Rollout.ParallelDeploys, nil
	}
	return 1, nil
}

// productionClients are the AWS clients of the steps, all from awsclient. The Lambda client is ONE
// ratelimit.Client: every call, read or write, goes through the one Limiter of the process (which
// shares the 15 req/s control plane quota of the account with the other deploys of the release),
// the reads that AWS throttles are sent again (12 attempts, Retry-After, each attempt paced), the SDK
// retryer is off (it would retry where the Limiter cannot see), and a write gets one attempt: the
// engine, X3, X5 and X6 own the retries of what mutates and read AWS (through the same retrying
// reader) before they declare "not applied". Invoke is data plane: the healthcheck owns its loop.
// Every other service keeps the SDK retryer with the defaults of awsclient.Tune. Every client comes
// from the same aws.Config (shared HTTP client and tracing).
func productionClients(cfg awssdk.Config, account string, limiter *ratelimit.Limiter) run.Clients {
	lam := lambdaclient.Lambda(cfg, limiter)
	api := httpapisteps.NewClient(cfg, account)
	return run.Clients{
		Lambda: lam, Reader: lam, Invoker: lam, Metrics: awsclient.CloudWatch(cfg), Aliases: lam, Triggers: lam, Lifecycle: lam,
		Permissions: lam, EventBridge: awsclient.EventBridge(cfg), IAM: resources.NewAWSIAMSingleAttempt(cfg), API: api, APIPerms: api,
		Logs: awsclient.Logs(cfg),
	}
}

// firstEnv is the first of names that is set and not blank.
func firstEnv(env func(string) string, names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(env(n)); v != "" {
			return v
		}
	}
	return ""
}
