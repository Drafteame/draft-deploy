// Package alias implements the alias and validation steps of the recoverable
// deploy (X6): PREFLIGHT, UPDATE_ALIAS, VALIDATE_STAGE and VALIDATE_SERVICE. It
// reuses the blue/green policy of internal/deployer/bluegreen.go (percentages,
// threshold, minimum of invocations, windows) through deployer.RolloutConfig,
// without modifying it: no value is repeated here.
//
// # The flow
//
//	Baseline          before publishing: reads the alias and CloudWatch (not a step)
//	PREFLIGHT         healthcheck of the new version, invoked directly, no traffic
//	UPDATE_ALIAS      10% to the new version     (and 50%)
//	VALIDATE_STAGE    healthcheck + error rate    after each shift
//	UPDATE_ALIAS      100%
//	VALIDATE_STAGE    bake
//	VALIDATE_SERVICE  the last step of every deploy (X5 deletes only after it)
//
// A healthy gradual deploy therefore ends with VALIDATE_SERVICE CONFIRMED. When
// a step FAILED after the alias moved, Rollout restores the previous version
// with an UPDATE_ALIAS (the only kind of step allowed after a FAILED one,
// Spec.AfterFailed) and a VALIDATE_SERVICE.
//
// # Two scenarios
//
//   - Low traffic (no datapoints, or fewer invocations in the lookback than MinInvocations; in strict stages
//     (Rollout.Strict) than strategy.RequiredBlueInvocations with the fixed reference inputs of DEV-930, which adds the blue rate rps_95), the
//     healthcheck is mandatory (ErrHealthcheckRequired before publishing) and
//     any error of the new version fails.
//   - With traffic: healthcheck plus error rate <= ErrorRateThreshold, and
//     CloudWatch must answer: with real traffic nobody approves blind.
//
// CloudWatch failing while reading the baseline fails the deploy before
// publishing (ErrBaselineUnavailable, class validation); failing in the middle of
// a deploy rolls it back (ErrValidation).
//
// # Moving an alias exposes traffic
//
// MoveAlias refuses (writing nothing, calling nothing) unless the target version
// exists and is the desired one, the alias is where the caller expects it, and
//
//   - a forward move finds a CONFIRMED PREFLIGHT with a passed healthcheck for
//     that same version in the ledger. The only way around it is
//     Move.NoHealthcheck, for a service that has no healthcheck configured
//     (allowed only with traffic); the zero value is the safe one;
//   - a rollback is never a public move: MoveAlias rejects Move.Rollback.
//     RollbackAlias (used by Rollout; R3/R4 call it too) restores 100% to the
//     Baseline's blue version or, with no Baseline, to the origin of a CONFIRMED
//     UPDATE_ALIAS of that function and alias in the ledger;
//   - From, when given, must be a version the alias serves now.
//
// Spec.Verify reads the alias, so a lost response is resolved by looking at AWS,
// never by repeating blind. UpdateAlias carries the RevisionId read when the move
// was decided (a stale one is a 412: verified, then FAILED or CONFIRMED).
//
// A 412 that only means "the RevisionId of the alias moved" is resent: an alias
// that has provisioned concurrency changes its RevisionId when the
// re-provisioning of a moved alias ends (T0 run 272be83e), which can happen between
// the read and the call. After a 412 the alias is read again and, only if its
// version and weights are exactly what the first read saw, the call is sent again
// with the new RevisionId (Lease.Guard right before it), up to three calls in all
// and with no wait, inside the same Call: one INTENT and one close in the ledger. A
// different routing is somebody else's change: the 412 is returned as it is, the
// engine verifies, and the step is FAILED (CONFIRMED if the alias already is where
// we wanted). Rollbacks and restores go through the same move, so they get the same.
//
// The Lambda client that mutates must be built with RetryMaxAttempts=1 (the
// engine does the retrying and, with Verify, reads AWS before declaring "not
// applied").
//
// # Parity with bluegreen.go, and where it differs (decisions)
//
// Same: escalones, threshold, minimum, windows (deployer.RolloutConfig); the
// healthcheck protocol; one alias healthcheck right away and one per minute
// during each wait (waitAndCheck); the policy of rolloutFailed; the three alias pings of
// checkAliasHealth(..., 3) after a new alias or a direct flip. bluegreen.go does not
// export healthCheckInterval (1 minute), the literal 3, the health ClientContext
// nor its CloudWatch read: they are repeated in this package (health.go) and
// must be kept in step by hand.
//
// Different, on purpose:
//
//   - VALIDATE_SERVICE (three alias pings) also closes the GRADUAL path, where
//     bluegreen.go does not ping three times: X5 only deletes after a
//     VALIDATE_SERVICE CONFIRMED, so every deploy ends with one.
//   - The bake is ONE ValidateStage of cfg.Bake; bluegreen iterates by Interval
//     (identical with the defaults, both 3 minutes).
//   - A throttled Invoke before the wait starts repeats the Call (the engine's
//     retry); during the wait it is retried in place up to three attempts with
//     the engine's backoff (a retry of the Call would repeat the whole wait); a
//     non-throttle error, or the attempts exhausted, is a failed healthcheck.
//   - With low traffic, CloudWatch failing in the middle of a deploy also rolls
//     back (as bluegreen.go, more conservative than the SPEC).
//   - A new alias whose VALIDATE_SERVICE fails stays on the new version with no
//     rollback (as bluegreen.go: there is nothing to restore); R1 blocks the op.
//   - With Health.Enabled=false VALIDATE_SERVICE is CONFIRMED with
//     {"healthcheck":"skipped"}; X5 treats that as not validated and blocks a
//     forward deletion.
//
// # Obligations for G1, R3 and R4
//
//   - Persist Baseline.BlueVersion and Baseline.Traffic and NEVER recompute the
//     Baseline once the alias moved: it would return BlueVersion=green or
//     ErrSplitTraffic.
//   - Rollout is not resumable. R3 must resolve the INTENT/UNKNOWN steps and then
//     go on with the rollback (RollbackAlias) from the persisted Baseline.
//   - PREFLIGHT, VALIDATE_STAGE and VALIDATE_SERVICE have no Verify: R3 must NOT
//     close them with one; they close FAILED.
//   - A canceled context or a lost lease in the middle of a validation leaves
//     the alias split and the step INTENT: R3/R4 must finish the rollback. G1
//     must cancel the context before the lease expires: the CloudWatch reads and
//     GetFunction/GetAlias carry no Guard.
//
// # Telemetry
//
// X6 owns recovery.validate (telemetry.ValidationInfo): one span per validation
// (the baseline, each preflight, stage and service check), a sibling of the
// recovery.step span of the same step. Neither attributes nor errors carry the
// body of a function response.
package alias

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Metrics is the CloudWatch read used by the baseline and the validation
// (*cloudwatch.Client satisfies it). It is declared here because awsapi has no
// CloudWatch interface yet.
type Metrics interface {
	GetMetricStatistics(ctx context.Context, in *cloudwatch.GetMetricStatisticsInput, opts ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error)
}

// Config configures New.
type Config struct {
	Engine  *engine.Engine
	Steps   engine.StepReader // the ledger, to prove the healthcheck passed
	PK      string
	OpID    string
	Lambda  awsapi.Lambda
	Invoker awsapi.LambdaInvoker
	Metrics Metrics
	Clock   engine.Clock // default engine.RealClock
	// Rollout is the blue/green policy; the zero value is
	// deployer.DefaultRolloutConfig().
	Rollout deployer.RolloutConfig
	// Stopper is the cooperative stop of the run (optional, contract-15): the waits that do not mutate (the
	// sleeps of a stage validation) give way to it and the step closes FAILED {"aborted":"stop"}.
	Stopper *engine.Stopper
}

// Controller runs the alias and validation steps of ONE operation.
type Controller struct {
	cfg Config
	// moved remembers, per function and alias, what the last SUCCESSFUL UpdateAlias of this
	// process answered (version, routing, RevisionId): the next forward move of the same alias
	// (the second step of a gradual rollout) starts from it instead of a GetAlias. If someone else moved
	// the alias since, the RevisionId guard of UpdateAlias refuses it (412) and updateAlias never
	// resends over a foreign change. A move that is not a success forgets it.
	mu    sync.Mutex
	moved map[string]aliasState
}

// New validates the configuration.
func New(cfg Config) (*Controller, error) {
	switch {
	case cfg.Engine == nil || cfg.Steps == nil || cfg.PK == "" || cfg.OpID == "":
		return nil, fmt.Errorf("%w: an engine, a step reader, a partition key and an operation id are required", ErrInvalidMove)
	case cfg.Lambda == nil || cfg.Invoker == nil || cfg.Metrics == nil:
		return nil, fmt.Errorf("%w: Lambda, an invoker and CloudWatch are required", ErrInvalidMove)
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.RealClock{}
	}
	if len(cfg.Rollout.Steps) == 0 {
		cfg.Rollout = deployer.DefaultRolloutConfig()
	}
	return &Controller{cfg: cfg, moved: map[string]aliasState{}}, nil
}

// Health is the healthcheck of the service (the same switches as
// deployer.DeployParams).
type Health struct {
	Enabled bool
	// Payload is the event of the invocation; empty means deployer's `{}`. See
	// deployer.BuildHealthPayload.
	Payload []byte
	// RequireHTTPStatus demands a 2xx statusCode in the response (HTTP handlers).
	RequireHTTPStatus bool
}

// Params says what is being rolled out.
type Params struct {
	Function string
	Alias    string
	// Version is the new (green) version, the result of PUBLISH_VERSION.
	Version string
	// Strategy is deployer.RolloutStrategyDirect to move all traffic at once (also
	// for provisioned concurrency, which cannot be split); anything else is the
	// gradual policy of deployer.RolloutConfig.
	Strategy deployer.RolloutStrategy
	Health   Health
	// Observed, when not nil, is the alias as the observation of the plan read it, in the
	// same process and moments before: Baseline uses it and makes no GetAlias (the account
	// quota of control plane calls is shared by every parallel deploy). MoveAlias never
	// uses it: it reads the alias again right before it writes.
	Observed *ObservedAlias
}

// ObservedAlias is the alias of one function as an observation saw it.
type ObservedAlias struct {
	// Exists is false when the function has no such alias.
	Exists bool
	// Routing is version -> weight (observe.FunctionSnapshot.AliasRouting): one entry
	// of weight 1 for a settled alias, more for a split one.
	Routing map[string]float64
}

// Baseline is what Baseline learned before publishing.
type Baseline struct {
	// BlueVersion is the version the alias points to; empty when it does not exist.
	BlueVersion string
	// Traffic is the class of the blue version; empty when it was not measured
	// (new alias, or direct strategy).
	Traffic     telemetry.TrafficClass
	Invocations int64
	WindowS     int64
	// TrafficRateRPS and TrafficRequiredRPS are the numbers behind Traffic (the rate that was measured and the one the class
	// needs, in requests per second). Not persisted: they are the trace of the classification.
	TrafficRateRPS, TrafficRequiredRPS float64
	// TrafficReason says why Traffic is empty when it should have been measured (TrafficReasonNewAlias,
	// TrafficReasonReadFailed). Not persisted: it is the trace of a fallback.
	TrafficReason string
}

// Why a Baseline has no traffic class (validation.traffic_class_reason).
const (
	TrafficReasonNewAlias   = "new_alias"
	TrafficReasonReadFailed = "metrics_read_failed"
)

// Outcome is how a Rollout ended.
type Outcome struct {
	Version        string
	BlueVersion    string
	Strategy       string
	FinalPercent   int
	RolledBack     bool
	RollbackReason string
}

// Step kinds this package writes.
const (
	kindPreflight = model.StepPreflight
	kindAlias     = model.StepUpdateAlias
	kindStage     = model.StepValidateStage
	kindService   = model.StepValidateService
)

func (c *Controller) now() time.Time { return c.cfg.Clock.Now() }
