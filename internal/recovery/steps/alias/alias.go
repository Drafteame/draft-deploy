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
//
// When a step FAILED after the alias moved, Rollout restores the previous version
// with an UPDATE_ALIAS (the only kind of step allowed after a FAILED one,
// Spec.AfterFailed) and a VALIDATE_SERVICE.
//
// # Two scenarios
//
//   - Low traffic (fewer than MinInvocations in the window, or no datapoints): the
//     healthcheck is mandatory (ErrHealthcheckRequired before publishing) and
//     any error of the new version fails.
//   - With traffic: healthcheck plus error rate <= ErrorRateThreshold, and
//     CloudWatch must answer: with real traffic nobody approves blind.
//
// CloudWatch failing while reading the baseline fails the deploy before
// publishing (ErrBaselineUnavailable); failing in the middle of a deploy rolls it
// back (ErrValidation).
//
// # Moving an alias exposes traffic
//
// MoveAlias refuses (writing nothing, calling nothing) unless the target version
// exists and is the desired one, the alias is where the caller expects it, and,
// for a forward move, the ledger holds a CONFIRMED PREFLIGHT for that same
// version (the healthcheck passed). Spec.Verify reads the alias, so a lost
// response is resolved by looking at AWS, never by repeating blind. The alias
// carries the RevisionId read when the move was decided.
//
// The Lambda client that mutates must be built with RetryMaxAttempts=1 (the
// engine does the retrying and, with Verify, reads AWS before declaring "not
// applied").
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
}

// Controller runs the alias and validation steps of ONE operation.
type Controller struct {
	cfg Config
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
	return &Controller{cfg: cfg}, nil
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
}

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
