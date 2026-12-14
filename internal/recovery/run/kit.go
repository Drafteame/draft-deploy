package run

import (
	"context"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/readcache"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/iam"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/secretsync"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/resources"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

// Clients are the AWS clients of the deploy. Lambda is required; the others are
// needed only for the steps that use them (a nil client leaves the matching Kit
// field nil, and a plan that needs it fails in buildPlan or in G1-B).
//
// Production wiring (obligations of CONTRACTS): the mutating Lambda client is
// built with RetryMaxAttempts=1 (X3, X5, X6 and the engine own the retries), and
// every client comes from the one aws.Config of the run
// (recovery.NewClientFactory) so the calls show up as spans of the trace.
type Clients struct {
	Lambda awsapi.Lambda
	// Reader reads Lambda for the observations and the prune listing (nil: Lambda).
	// The production wiring gives it a client with the SDK's default retryer: a 429 on
	// a read must not abort a plan, while Lambda (single attempt) mutates.
	Reader    awsapi.LambdaReader
	Invoker   awsapi.LambdaInvoker
	Metrics   alias.Metrics
	Aliases   awsapi.LambdaAliasLister
	Triggers  triggers.LambdaAPI
	Lifecycle lifecycle.TriggerLister
	// Permissions is the client of the Lambda resource policy (X7/X8).
	Permissions triggers.PermissionAPI
	EventBridge triggers.EventBridgeAPI
	IAM         resources.IAM
	// Secrets is the Secrets Manager store of the SYNC_SECRETS step and of the deletion of the keys that left the file.
	Secrets  secrets.Store
	API      apiv2.APIGatewayV2
	APIPerms apiv2.LambdaPermissions
	// Logs sets the retention of the log groups after a forward deploy, as the
	// non-recoverable deploy does. Optional: nil skips it (no retention applied).
	Logs awsapi.CloudWatchLogs
}

// Kit holds the steps of ONE operation, wired with the lease Guard. G1-B runs
// the plan through it. Build it with newKit (Run does).
type Kit struct {
	Engine *engine.Engine
	// Stopper is the cooperative stop of the run (contract-15): the parallel executor sets it on the first
	// failure; the serial path never does.
	Stopper   *engine.Stopper
	Revisions *lambdasteps.Revisions
	// retry is set only for a resumed operation whose ledger ends at a FAILED step (see retryRunner).
	retry     *retryRunner
	Lambda    *lambdasteps.Steps
	Lifecycle *lifecycle.Steps
	Runtime   *runtime.Steps
	// Alias, IAM, HTTPAPI and Triggers are nil when their clients were not given.
	Alias    *alias.Controller
	IAM      *iam.Steps
	Secrets  *secretsync.Steps
	HTTPAPI  *httpapisteps.Steps
	Triggers *triggers.Steps
}

type kitInput struct {
	pk, opID, execID string
	lease            *store.Lease
	store            *store.Store
	clients          Clients
	clock            engine.Clock
	observed         model.Snapshot
	rollout          deployer.RolloutConfig
	// guard overrides lease.Guard (tests only).
	guard func() error
	// retryFailed is set by resume: the first step the steps send after a ledger that ends FAILED is the explicit
	// retry of that step (see retryRunner).
	retryFailed bool
}

// newKit wires the steps. Guard (lease.Guard) goes to X3 (Config.Guard), X5
// (Steps.Guard), X8 and the permissions writer; X7 is wired with
// r := NewRevisions(); s := New(Config{OnRevision: r.OnRevision}); r.Bind(s) and
// seeded with the RevisionId of the observation.
func newKit(ctx context.Context, k kitInput) (*Kit, error) {
	if k.clients.Lambda == nil {
		return nil, fmt.Errorf("%w: a Lambda client is required", ErrInvalidInput)
	}
	stopper := engine.NewStopper()
	eng, err := engine.New(ctx, engine.Config{PK: k.pk, OpID: k.opID, ExecutionID: k.execID, Lease: k.lease, Steps: k.store, Clock: k.clock, Resume: k.retryFailed, Stopper: stopper})
	if err != nil {
		return nil, err
	}
	guard := k.lease.Guard
	if k.guard != nil {
		guard = k.guard
	}
	kit := &Kit{Engine: eng, Stopper: stopper, Revisions: lambdasteps.NewRevisions()}
	var runner stepRunner = eng
	// With lanes any lane may end FAILED (a step closed "not applied"), and the engine does not list lanes: a resume always
	// wraps, which is harmless (the flag only matters behind a FAILED row, and it is spent by the first step of each lane).
	if k.retryFailed {
		kit.retry = &retryRunner{eng: eng}
		runner = kit.retry
	}
	kit.Lambda, err = lambdasteps.New(lambdasteps.Config{Engine: runner, Lambda: k.clients.Lambda, OpID: k.opID, Guard: guard, OnRevision: kit.Revisions.OnRevision, Clock: k.clock})
	if err != nil {
		return nil, err
	}
	kit.Revisions.Bind(kit.Lambda)
	for _, fs := range k.observed.Functions {
		if fs.Exists {
			kit.Revisions.Seed(fs.Name, fs.RevisionID)
		}
	}
	kit.Lifecycle = &lifecycle.Steps{
		Engine: runner, Ledger: k.store, PK: k.pk, OpID: k.opID, Lambda: k.clients.Lambda, Guard: guard,
		Aliases: k.clients.Aliases, Triggers: k.clients.Lifecycle, Clock: k.clock, StrongGuard: k.strongGuard(),
	}
	kit.Runtime = &runtime.Steps{Lambda: k.clients.Lambda, Clock: k.clock, Guard: eng.GuardCall}
	if k.clients.Invoker != nil && k.clients.Metrics != nil {
		kit.Alias, err = alias.New(alias.Config{Engine: eng, Steps: k.store, PK: k.pk, OpID: k.opID, Lambda: k.clients.Lambda, Invoker: k.clients.Invoker, Metrics: k.clients.Metrics, Clock: k.clock, Rollout: k.rollout, Stopper: stopper})
		if err != nil {
			return nil, err
		}
	}
	if k.clients.IAM != nil {
		if kit.IAM, err = iam.New(iam.Config{Engine: runner, IAM: k.clients.IAM, Guard: guard}); err != nil {
			return nil, err
		}
	}
	if k.clients.Secrets != nil {
		if kit.Secrets, err = secretsync.New(secretsync.Config{Engine: runner, Store: k.clients.Secrets, Guard: guard}); err != nil {
			return nil, err
		}
	}
	if k.clients.API != nil {
		if kit.HTTPAPI, err = httpapisteps.New(httpapisteps.Config{Engine: runner, API: k.clients.API, Permissions: k.clients.APIPerms, Ledger: k.store, PK: k.pk, OpID: k.opID, Guard: guard}); err != nil {
			return nil, err
		}
	}
	if k.clients.Triggers != nil && k.clients.EventBridge != nil && k.clients.Permissions != nil {
		perms := triggers.NewRevisionPermissions(kit.Revisions, k.clients.Permissions, guard)
		if kit.Triggers, err = triggers.New(triggers.Config{Engine: runner, Lambda: k.clients.Triggers, EventBridge: k.clients.EventBridge, Permissions: perms, Ledger: k.store, PK: k.pk, OpID: k.opID, Guard: guard, StrongGuard: k.strongGuard()}); err != nil {
			return nil, err
		}
	}
	return kit, nil
}

// onboardCFN is the CloudFormation client Onboard needs.
type onboardCFN = awsapi.CloudFormation

// ResolveCreate closes a CREATE_FUNCTION left INTENT or UNKNOWN (a cut process, a
// lost answer) by reading AWS. It ALWAYS uses X5's strict verifier
// (Lifecycle.VerifyCreate: the function must exist, be Active and carry the code
// and the settings of the input), never X2's lenient Verifier.CreateFunction, which
// would confirm a function that merely has the same name. R3 calls it with the
// CreateInput of the planned step.
func (k *Kit) ResolveCreate(ctx context.Context, in lifecycle.CreateInput) (engine.Result, error) {
	return k.Engine.Resolve(ctx, engine.ResolveSpec{Function: in.Name, Verify: k.Lifecycle.VerifyCreate(in)})
}

// reader is the client that observes: Reader, or Lambda when none was given.
func (c Clients) reader() awsapi.LambdaReader {
	if c.Reader != nil {
		return c.Reader
	}
	return c.Lambda
}

// withReadCache puts the per-deploy read cache (readcache) in front of the Lambda
// and Reader clients, so the observation, the publish step and the prune share the
// version list and the plan's "no async / no provisioned concurrency" answers are
// not asked again at the close. Everything else in Clients is untouched. The cache
// is Deps.ReadCache (made here when nil).
func (d Deps) withReadCache() Deps {
	if d.Clients.Lambda == nil {
		return d
	}
	if d.ReadCache == nil {
		d.ReadCache = readcache.New()
	}
	d.Clients.Lambda = d.ReadCache.Lambda(d.Clients.Lambda)
	if d.Clients.Reader != nil {
		d.Clients.Reader = d.ReadCache.ReadLambda(d.Clients.Reader)
	}
	return d
}

// strongGuard is Lease.GuardStrong, the guard of the calls that destroy something and that Lambda cannot fence
// (DEV-898). A test that overrides the guard keeps its own and gets none.
func (k kitInput) strongGuard() func(context.Context) error {
	if k.guard != nil || k.lease == nil {
		return nil
	}
	return k.lease.GuardStrong
}
