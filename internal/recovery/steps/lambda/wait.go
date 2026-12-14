package lambda

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Default polling of a function that is updating.
const (
	DefaultPollInterval = 2 * time.Second
	DefaultReadyTimeout = 5 * time.Minute
)

var errWaitTimeout = errors.New("lambda steps: wait for the update ran out of time")

func inProgress(c *lambdatypes.FunctionConfiguration) bool {
	return c.LastUpdateStatus == lambdatypes.LastUpdateStatusInProgress || c.State == lambdatypes.StatePending
}

func (s *Steps) getFunction(ctx context.Context, fn, qualifier string) (*lambdatypes.FunctionConfiguration, error) {
	in := &awslambda.GetFunctionInput{FunctionName: aws.String(fn)}
	if qualifier != "" {
		in.Qualifier = aws.String(qualifier)
	}
	out, err := s.api.GetFunction(ctx, in)
	if err != nil {
		return nil, safe("GetFunction", err)
	}
	if out.Configuration == nil {
		return nil, fmt.Errorf("lambda steps: GetFunction(%s) returned no configuration", fn)
	}
	return out.Configuration, nil
}

// deadline is the time a step may spend waiting for Lambda in total. It is taken
// once per step, not per attempt: the engine calls again after ErrBusy, and each
// attempt must not get a new full timeout.
func (s *Steps) deadline() time.Time { return s.clock.Now().Add(s.readyTimeout) }

// settle reads a function configuration ($LATEST when qualifier is empty)
// until Lambda is not updating it (LastUpdateStatus InProgress, or State Pending,
// which is also what a new version with SnapStart reports). The first read opens
// no span; when it is busy the polls are wrapped in recovery.step.wait with
// step.wait_ms and step.wait.polls (engine.StartWait). A status of Failed is
// returned as it is: the caller decides what it means. A function that does not
// settle before deadline gives errWaitTimeout.
//
// Rule 5: the engine's Guard ran before the Call, but a wait can last minutes, so
// Steps.guard runs again before every poll read.
//
// afterCall says that a mutating call was already accepted. Then a failed read, a
// refused guard or a timeout is ambiguous, not a rejection: the error is marked
// with engine.ErrResultUnknown so the step is left UNKNOWN and verified. Before
// the call, errors are returned raw and the engine classifies them (a busy
// function is ErrBusy, a conflict it retries).
func (s *Steps) settle(ctx context.Context, fn, qualifier string, afterCall bool, deadline time.Time) (cfg *lambdatypes.FunctionConfiguration, err error) {
	fail := func(what string, err error) error {
		if afterCall {
			return unknownAfterCall(what, err)
		}
		return err
	}
	cfg, err = s.getFunction(ctx, fn, qualifier)
	if err != nil {
		return nil, fail("read the function", err)
	}
	if !inProgress(cfg) {
		return cfg, nil
	}
	wctx, done := engine.StartWait(ctx)
	var polls int64
	defer func() { done(polls, err) }()
	for inProgress(cfg) {
		if !s.clock.Now().Before(deadline) {
			if afterCall {
				return nil, unknownAfterCall("wait for the update", errWaitTimeout)
			}
			return nil, fmt.Errorf("%w: %w", ErrBusy, errWaitTimeout)
		}
		if err = s.clock.Sleep(wctx, s.pollInterval); err != nil {
			return nil, fail("sleep", err)
		}
		if err = s.guard(); err != nil {
			return nil, fail("guard", err)
		}
		polls++
		cfg, err = s.getFunction(wctx, fn, qualifier)
		switch {
		case err == nil:
		case telemetry.ClassifyError(err) == telemetry.ClassThrottle:
			cfg, err = &lambdatypes.FunctionConfiguration{LastUpdateStatus: lambdatypes.LastUpdateStatusInProgress}, nil
		default:
			return nil, fail("read the function", err)
		}
	}
	return cfg, nil
}

// settled is settle for the call of a step, after the mutation: Failed is the
// failure of the step. It gets its own full timeout.
func (s *Steps) settled(ctx context.Context, fn string) (*lambdatypes.FunctionConfiguration, error) {
	cfg, err := s.settle(ctx, fn, "", true, s.deadline())
	if err != nil {
		return nil, err
	}
	if cfg.LastUpdateStatus == lambdatypes.LastUpdateStatusFailed {
		// Only the reason code (an enum), never the free text AWS sends.
		return nil, fmt.Errorf("%w: reason code %s", ErrUpdateFailed, cfg.LastUpdateStatusReasonCode)
	}
	return cfg, nil
}
