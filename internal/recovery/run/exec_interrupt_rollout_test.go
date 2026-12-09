package run

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
)

// cancelOnMetrics cancels the work context at the first CloudWatch read after the alias moved, like SIGINT in the middle of a
// validation, and answers that read the way the SDK answers a canceled call.
type batchMetrics interface {
	alias.Metrics
	GetMetricData(context.Context, *cloudwatch.GetMetricDataInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error)
}

type cancelOnMetrics struct {
	batchMetrics
	moved  *atomic.Bool
	cancel context.CancelFunc
}

func (c *cancelOnMetrics) stop() error {
	if !c.moved.Load() {
		return nil
	}
	c.cancel()
	return fmt.Errorf("operation error CloudWatch: %w", context.Canceled)
}

func (c *cancelOnMetrics) GetMetricData(ctx context.Context, in *cloudwatch.GetMetricDataInput, o ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	if err := c.stop(); err != nil {
		return nil, err
	}
	return c.batchMetrics.GetMetricData(ctx, in, o...)
}

func (c *cancelOnMetrics) GetMetricStatistics(ctx context.Context, in *cloudwatch.GetMetricStatisticsInput, o ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	if err := c.stop(); err != nil {
		return nil, err
	}
	return c.batchMetrics.GetMetricStatistics(ctx, in, o...)
}

// flagAliasMove records that an UPDATE_ALIAS was applied.
type flagAliasMove struct {
	awsapi.Lambda
	moved *atomic.Bool
}

func (c *flagAliasMove) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	out, err := c.Lambda.UpdateAlias(ctx, in, o...)
	c.moved.Store(true)
	return out, err
}

// failAliasMove is an UPDATE_ALIAS that is in flight when the signal arrives: the context is canceled and the call fails without
// an answer, so the step is left open (INTENT) and AWS may or may not have applied it.
type failAliasMove struct {
	awsapi.Lambda
	cancel context.CancelFunc
}

func (c *failAliasMove) UpdateAlias(context.Context, *lambda.UpdateAliasInput, ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	c.cancel()
	return nil, errors.New("read tcp: connection reset by peer")
}

// cancelAfterAliasMove cancels the work context as soon as an UPDATE_ALIAS has been applied.
type cancelAfterAliasMove struct {
	awsapi.Lambda
	cancel context.CancelFunc
}

func (c *cancelAfterAliasMove) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	out, err := c.Lambda.UpdateAlias(ctx, in, o...)
	c.cancel()
	return out, err
}

// newVersionPercent is the share of the traffic of the alias of f00 that the new version (2) has.
func (e *env) newVersionPercent(t *testing.T) int {
	t.Helper()
	out, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: ptr(e.names["f00"]), Name: ptr("live")})
	if err != nil {
		t.Fatal(err)
	}
	if *out.FunctionVersion != "2" {
		return 0
	}
	rest := 0.0
	if out.RoutingConfig != nil {
		for _, w := range out.RoutingConfig.AdditionalVersionWeights {
			rest += w
		}
	}
	return int(math.Round((1 - rest) * 100))
}

// stoppedRollout runs a gradual deploy (10 percent, then 100) of `functions` functions on dev (one function runs the serial executor, two the parallel one: they hold in different places) with a work context that the test cancels
// the way SIGINT does (a plain context.Canceled), at the moment `arm` picks, and returns what the run left: the error, the
// state, the operation, its steps and the aliases.
func stoppedRollout(t *testing.T, functions int, arm func(d *Deps, e *env, cancel context.CancelFunc)) (*env, Report, error, model.State) {
	t.Helper()
	e, in, _, d := pollService(t, functions, "dev", healthy(30*time.Second))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	arm(&d, e, cancel)
	rep, err := Deploy(ctx, d, in)
	st, gerr := e.store.GetState(t.Context(), rPK)
	if gerr != nil {
		t.Fatal(gerr)
	}
	return e, rep, err, st
}

// requireCleanCut: the operation stays RUNNING forward, the reservation is released, the outcome is `interrupted` and the alias
// is left where the rollout put it (10 percent on the new version).
func requireCleanCut(t *testing.T, e *env, rep Report, err error, st model.State) {
	t.Helper()
	var be *BlockedError
	if err == nil || errors.As(err, &be) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want an interruption that is not a block", err)
	}
	var ie *InterruptedError
	if !errors.As(err, &ie) || rep.ExitCode != 4 {
		t.Fatalf("err = %T, exit %d, want *InterruptedError and exit 4", err, rep.ExitCode)
	}
	if st.LeaseOwner != "" || st.LeaseExpiresAt != 0 || st.Availability != model.AvailabilityBusy {
		t.Fatalf("state = %+v, want BUSY with the reservation released", st)
	}
	op, _ := e.store.GetOp(t.Context(), rPK, rep.OperationID)
	if op.Status != model.OpRunning || op.Direction != model.DirectionForward {
		t.Fatalf("op = %s/%s, want RUNNING/FORWARD", op.Status, op.Direction)
	}
	if rep.Result != "IN_PROGRESS" || rep.ExitCode != ExitInProgress {
		t.Fatalf("report = %+v", rep)
	}
	if id, _ := ClassifyOutcome(err, rep, "svc", "dev"); id != outcome.Interrupted {
		t.Fatalf("outcome = %s, want interrupted", id)
	}
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Status == model.StepFailed || (r.Status != model.StepConfirmed && r.Kind != model.StepValidateStage && r.Kind != model.StepValidateService) {
			t.Fatalf("step %s is %s", r.Kind, r.Status)
		}
	}
	if got := e.newVersionPercent(t); got != 10 {
		t.Fatalf("the new version has %d%% of the traffic, want the 10%% the rollout left", got)
	}
}

// A signal during the hold of the 10 percent stage: the VALIDATE_STAGE step is open, but it only reads metrics.
func TestInterruptInTheHoldIsClean(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d functions", n), func(t *testing.T) {
			e, rep, err, st := stoppedRollout(t, n, func(d *Deps, _ *env, cancel context.CancelFunc) {
				sleep := d.Sleep
				d.Sleep = func(c context.Context, dur time.Duration) error {
					cancel()
					return sleep(c, dur)
				}
			})
			requireCleanCut(t, e, rep, err, st)
		})
	}
}

// A signal right after the UPDATE_ALIAS that split the traffic: every step is CONFIRMED and none has started.
func TestInterruptRightAfterTheAliasMoveIsClean(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d functions", n), func(t *testing.T) {
			e, rep, err, st := stoppedRollout(t, n, func(d *Deps, _ *env, cancel context.CancelFunc) {
				d.Clients.Lambda = &cancelAfterAliasMove{Lambda: d.Clients.Lambda, cancel: cancel}
			})
			requireCleanCut(t, e, rep, err, st)
		})
	}
}

// A signal while the stage is being validated (CloudWatch is being read).
func TestInterruptWhileValidatingTheStageIsClean(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d functions", n), func(t *testing.T) {
			e, rep, err, st := stoppedRollout(t, n, func(d *Deps, _ *env, cancel context.CancelFunc) {
				moved := &atomic.Bool{}
				d.Clients.Lambda = &flagAliasMove{Lambda: d.Clients.Lambda, moved: moved}
				d.Clients.Metrics = &cancelOnMetrics{batchMetrics: d.Clients.Metrics.(batchMetrics), moved: moved, cancel: cancel}
				sleep := d.Sleep // the clock of the tests does not look at the context, the real one does
				d.Sleep = func(c context.Context, dur time.Duration) error {
					if err := c.Err(); err != nil {
						return err
					}
					return sleep(c, dur)
				}
			})
			requireCleanCut(t, e, rep, err, st)
		})
	}
}

// A signal in the middle of a step (the alias move is in flight and its answer is lost) is a DIRTY cut: the operation blocks, the
// reservation is kept until it expires, and the outcome is not `interrupted`.
func TestInterruptMidStepOfTheRolloutIsDirty(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d functions", n), func(t *testing.T) {
			e, rep, err, st := stoppedRollout(t, n, func(d *Deps, _ *env, cancel context.CancelFunc) {
				d.Clients.Lambda = &failAliasMove{Lambda: d.Clients.Lambda, cancel: cancel}
			})
			var be *BlockedError
			if !errors.As(err, &be) {
				t.Fatalf("err = %v, want the operation blocked", err)
			}
			if st.LeaseOwner == "" || st.LeaseExpiresAt == 0 || st.Availability != model.AvailabilityBlocked {
				t.Fatalf("state = %+v, want BLOCKED with the reservation kept", st)
			}
			if id, _ := ClassifyOutcome(err, rep, "svc", "dev"); id == outcome.Interrupted {
				t.Fatalf("outcome = %s, a cut in the middle of a step is not an interruption", id)
			}
			open := false
			for _, r := range e.steps(t, rep.OperationID) {
				open = open || r.Status == model.StepIntent || r.Status == model.StepUnknown
			}
			if !open {
				t.Fatal("the ledger has no step left open: the cut was not mid-step")
			}
			if !slices.ContainsFunc(rep.Warnings, func(w string) bool { return strings.Contains(w, "not at a clean cut") }) {
				t.Fatalf("the log does not say why the cut was not clean: %v", rep.Warnings)
			}
		})
	}
}

// The state a canceled combined run left in dev: UPDATE_CODE, UPDATE_PUBLISHED_CONFIG, PUBLISH_VERSION, PREFLIGHT and UPDATE_ALIAS all
// CONFIRMED, nothing INTENT or UNKNOWN, the alias split 10% new and 90% previous. It is a clean cut: the operation is RUNNING, the
// reservation is released and the outcome says where each function stands.
func TestInterruptWithEveryStepConfirmedAndTheAliasSplit(t *testing.T) {
	e, rep, err, st := stoppedRollout(t, 2, func(d *Deps, _ *env, cancel context.CancelFunc) {
		d.Clients.Lambda = &cancelAfterAliasMove{Lambda: d.Clients.Lambda, cancel: cancel}
	})
	requireCleanCut(t, e, rep, err, st)
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Status != model.StepConfirmed {
			t.Fatalf("step %s is %s, want every step CONFIRMED", r.Kind, r.Status)
		}
	}
	o := BuildOutcome(err, rep, "svc", "dev", outcome.Env{})
	if o.ID != outcome.Interrupted || o.Title != "svc: the deploy was interrupted" || o.ImpactKind != "interrupted" {
		t.Fatalf("outcome = %s %q (%s)", o.ID, o.Title, o.ImpactKind)
	}
	if want := "Live traffic is split: f00 10% on v2 (new) \u00b7 90% on v1 (previous); f01 10% on v2 (new) \u00b7 90% on v1 (previous)."; o.Impact != want {
		t.Fatalf("impact = %q, want %q", o.Impact, want)
	}
	for _, f := range o.Functions {
		if f.Result != "SPLIT" || f.Percent != 10 || f.From != "1" || f.To != "2" {
			t.Fatalf("function %+v, want result SPLIT at 10%% from v1 to v2", f)
		}
	}
	if len(o.Functions) != 2 {
		t.Fatalf("functions = %+v", o.Functions)
	}
	if want := "Resume to finish the rollout, or roll back to v1. New deploys wait until then."; o.Action != want {
		t.Fatalf("action = %q, want %q", o.Action, want)
	}
}
