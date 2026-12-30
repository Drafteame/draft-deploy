package alias

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

var versionNumber = regexp.MustCompile(`^[0-9]+$`)

// startValidation opens recovery.validate. The span is a sibling of the
// recovery.step span of the step it belongs to (the step runs under ctx, not
// under the validate span). The returned finish function, deferred AFTER
// telemetry.EndWith, writes the final ValidationInfo before the span ends.
func startValidation(ctx context.Context, info *telemetry.ValidationInfo, errp *error, decide bool) (end func(error), finish func()) {
	if decide { // a validation that decides is part of the rollout; the baseline is part of prepare
		ctx = telemetry.InRollout(ctx)
	}
	vctx, end := telemetry.Start(ctx, telemetry.SpanValidate)
	return end, func() {
		if decide {
			switch {
			case *errp != nil:
				info.Decision = telemetry.DecisionRollback
			case info.Decision == "": // a judge may have said insufficient_data
				info.Decision = telemetry.DecisionPromote
			}
		}
		telemetry.Annotate(vctx, *info)
	}
}

func (c *Controller) trafficInfo(b Baseline) telemetry.ValidationInfo {
	return telemetry.ValidationInfo{
		TrafficClass: b.Traffic,
		Invocations:  b.Invocations,
		WindowS:      int64(c.cfg.Rollout.EvaluationWindow / time.Second),
		Threshold:    c.cfg.Rollout.ErrorRateThreshold,
	}
}

// Baseline reads the alias and, for a gradual rollout of an existing alias, the
// traffic of the blue version. It runs BEFORE publishing and changes nothing: if
// CloudWatch cannot answer (ErrBaselineUnavailable), or the traffic is low and
// there is no healthcheck (ErrHealthcheckRequired), the deploy fails here.
func (c *Controller) Baseline(ctx context.Context, p Params) (b Baseline, err error) {
	info := telemetry.ValidationInfo{}
	end, finish := startValidation(ctx, &info, &err, false)
	defer telemetry.EndWith(end, &err)()
	defer finish()

	cur, exists, err := c.baselineAlias(ctx, p)
	if err != nil {
		return b, fmt.Errorf("reading alias: %w", err)
	}
	if !exists {
		b.TrafficReason = TrafficReasonNewAlias
		info = telemetry.ValidationInfo{TrafficClass: telemetry.TrafficUnmeasured, TrafficClassReason: b.TrafficReason}
		return b, nil
	}
	if len(cur.weights) > 0 {
		return b, ErrSplitTraffic
	}
	b.BlueVersion = cur.version
	if p.Strategy == deployer.RolloutStrategyDirect {
		b = c.directTraffic(ctx, b, p, cur.version)
		if b.Traffic == "" {
			info = telemetry.ValidationInfo{TrafficClass: telemetry.TrafficUnmeasured, TrafficClassReason: b.TrafficReason}
		} else {
			info = c.trafficInfo(b)
			info.WindowS = b.WindowS
			info.TrafficRateRPS, info.TrafficRequiredRPS = b.TrafficRateRPS, b.TrafficRequiredRPS
		}
		return b, nil
	}
	cfg := c.cfg.Rollout
	required := cfg.MinInvocations
	if cfg.Strict && len(cfg.Steps) > 0 {
		// Fixed reference inputs, not the stage and hold of the plan (see strategy.ReferenceStagePct).
		required = strategy.RequiredBlueInvocationsReference(cfg.TrafficLookback, cfg.MinInvocations)
	}
	b, err = c.baselineTraffic(ctx, b, p.Function, p.Alias, cur.version, required)
	if err != nil {
		info.CloudWatchError = true
		return b, fmt.Errorf("%w: %w", ErrBaselineUnavailable, err)
	}
	info = c.trafficInfo(b)
	info.TrafficRateRPS, info.TrafficRequiredRPS = b.TrafficRateRPS, b.TrafficRequiredRPS
	if b.Traffic == telemetry.TrafficLow && !p.Health.Enabled {
		return b, ErrHealthcheckRequired
	}
	return b, nil
}

// baselineAlias is the alias Baseline starts from: the one the plan observed (Params.Observed)
// or, without it, a GetAlias.
func (c *Controller) baselineAlias(ctx context.Context, p Params) (aliasState, bool, error) {
	if o := p.Observed; o != nil {
		switch {
		case !o.Exists:
			return aliasState{}, false, nil
		case len(o.Routing) == 1:
			for v := range o.Routing {
				return aliasState{version: v}, true, nil
			}
		case len(o.Routing) > 1:
			// Split: Baseline refuses it, whatever the weights are.
			return aliasState{weights: o.Routing}, true, nil
		}
	}
	return c.getAlias(ctx, p.Function, p.Alias)
}

// remember keeps the answer of a successful UpdateAlias for the next move of the alias.
func (c *Controller) remember(m Move, out *lambda.UpdateAliasOutput) {
	if out == nil || aws.ToString(out.FunctionVersion) != m.Version || aws.ToString(out.RevisionId) == "" {
		return
	}
	st := aliasState{version: aws.ToString(out.FunctionVersion), revision: aws.ToString(out.RevisionId)}
	if out.RoutingConfig != nil {
		st.weights = out.RoutingConfig.AdditionalVersionWeights
	}
	c.mu.Lock()
	c.moved[movedKey(m.Function, m.Alias)] = st
	c.mu.Unlock()
}

func movedKey(function, alias string) string { return function + ":" + alias }

// moveStart is the alias a forward move starts from: what this process's last successful
// UpdateAlias of it answered (used once), else a GetAlias. A rollback always reads.
func (c *Controller) moveStart(ctx context.Context, m Move) (aliasState, bool, error) {
	c.mu.Lock()
	st, ok := c.moved[movedKey(m.Function, m.Alias)]
	delete(c.moved, movedKey(m.Function, m.Alias))
	c.mu.Unlock()
	if ok && !m.Rollback {
		return st, true, nil
	}
	return c.getAlias(ctx, m.Function, m.Alias)
}

type aliasState struct {
	version  string
	revision string
	weights  map[string]float64
}

func (c *Controller) getAlias(ctx context.Context, function, name string) (aliasState, bool, error) {
	out, err := c.cfg.Lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(function), Name: aws.String(name)})
	if err != nil {
		var nf *lambdatypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return aliasState{}, false, nil
		}
		return aliasState{}, false, err
	}
	st := aliasState{version: aws.ToString(out.FunctionVersion), revision: aws.ToString(out.RevisionId)}
	if out.RoutingConfig != nil {
		st.weights = out.RoutingConfig.AdditionalVersionWeights
	}
	return st, true, nil
}

func canonical(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// Fields are declared in alphabetical order: encoding/json keeps struct order, and
// the ledger wants canonical JSON (sorted keys).
type preflightDesired struct {
	Function  string `json:"function"`
	Kind      string `json:"kind"`
	Qualifier string `json:"qualifier"`
}

func preflightDesiredOf(function, version string) string {
	return canonical(preflightDesired{Function: function, Kind: "healthcheck", Qualifier: version})
}

// Preflight is the PREFLIGHT step: the healthcheck invoked directly on the new
// version, before it gets any traffic. A pass is recorded in the ledger; that
// record is what MoveAlias requires.
func (c *Controller) Preflight(ctx context.Context, p Params, b Baseline) (err error) {
	ctx = ratelimit.WithPhase(ctx, "preflight")
	info := c.trafficInfo(b)
	end, finish := startValidation(ctx, &info, &err, true)
	defer telemetry.EndWith(end, &err)()
	defer finish()
	if !p.Health.Enabled {
		return ErrHealthcheckRequired
	}
	_, err = c.cfg.Engine.Run(ctx, engine.Spec{
		Kind: kindPreflight, Function: p.Function, Desired: preflightDesiredOf(p.Function, p.Version),
		Call: func(ctx context.Context) (string, error) {
			telemetry.Annotate(ctx, telemetry.LambdaVersion(p.Version))
			err := c.healthcheck(telemetry.PreflightHealth(ctx), p, p.Version, &info, true)
			// What the health invoke answered goes to the span of the function (ok or not).
			telemetry.Annotate(ctx, telemetry.ValidationInfo{HealthcheckStatus: info.HealthcheckStatus, HealthcheckLatencyMS: info.HealthcheckLatencyMS})
			if err != nil {
				return "", err
			}
			return canonical(struct {
				Healthcheck string `json:"healthcheck"`
				Status      int64  `json:"status"`
			}{"passed", info.HealthcheckStatus}), nil
		},
	})
	return err
}

// Move is one UPDATE_ALIAS: traffic to Version, with the rest (100-GreenPercent)
// to Blue.
type Move struct {
	Function string
	Alias    string
	// Version is the target (green) version: a published version number.
	Version string
	// CodeSha256, when set, must be the code hash of Version (the plan's).
	CodeSha256 string
	// GreenPercent is the traffic of Version, 1 to 100.
	GreenPercent int
	// Blue keeps the rest of the traffic; required below 100.
	Blue string
	// From is the version the alias must point to now (or already point to
	// Version); empty when the alias does not exist and this move creates it.
	From string
	// NoHealthcheck is the one legitimate way to skip the PREFLIGHT gate: the
	// service has no healthcheck configured (allowed only with traffic: Baseline
	// rejects low traffic without one). The zero value is the safe one: a forward
	// move needs a passed PREFLIGHT for Version in the ledger.
	NoHealthcheck bool
	// Rollback is reserved for RollbackAlias: the public MoveAlias rejects it
	// (ErrInvalidMove). A rollback is the only step allowed after a FAILED one
	// (Spec.AfterFailed), so it cannot be something a caller asks for.
	Rollback bool
}

type moveDesired struct {
	Alias        string `json:"alias"`
	Blue         string `json:"blue"`
	From         string `json:"from"`
	Function     string `json:"function"`
	GreenPercent int    `json:"greenPercent"`
	Version      string `json:"version"`
}

func (m Move) check() error {
	switch {
	case m.Function == "" || m.Alias == "":
		return fmt.Errorf("%w: function and alias are required", ErrInvalidMove)
	case !versionNumber.MatchString(m.Version):
		return fmt.Errorf("%w: %q is not a published version number", ErrInvalidMove, m.Version)
	case m.GreenPercent < 1 || m.GreenPercent > 100:
		return fmt.Errorf("%w: %d%% is not between 1 and 100", ErrInvalidMove, m.GreenPercent)
	case m.GreenPercent < 100 && (!versionNumber.MatchString(m.Blue) || m.Blue == m.Version):
		return fmt.Errorf("%w: a split needs a blue version different from the target", ErrInvalidMove)
	case m.GreenPercent == 100 && m.Blue != "":
		return fmt.Errorf("%w: blue only makes sense below 100%%", ErrInvalidMove)
	case m.Rollback && m.NoHealthcheck:
		return fmt.Errorf("%w: a rollback restores a known version and has no healthcheck gate", ErrInvalidMove)
	case m.From == "" && m.GreenPercent != 100:
		return fmt.Errorf("%w: creating an alias is a 100%% move", ErrInvalidMove)
	}
	return nil
}

// fromIsLive: From is a version the alias serves now (its primary one or one that
// receives a share). A rollback may also find the alias already at its destination.
func (m Move) fromIsLive(a aliasState) bool {
	if _, split := a.weights[m.From]; split || a.version == m.From {
		return true
	}
	return m.Rollback && a.version == m.Version
}

// sameRouting: the alias serves the version and the weights a serves, whatever its RevisionId.
func (a aliasState) sameRouting(b aliasState) bool {
	return a.version == b.version && maps.Equal(a.weights, b.weights)
}

func (m Move) matches(a aliasState) bool {
	if a.version != m.Version {
		return false
	}
	if m.GreenPercent == 100 {
		return len(a.weights) == 0
	}
	return len(a.weights) == 1 && math.Abs(a.weights[m.Blue]-float64(100-m.GreenPercent)/100) < 1e-9
}

// cleared reports whether the ledger holds a PREFLIGHT CONFIRMED with a passed
// healthcheck for this version.
func (c *Controller) cleared(ctx context.Context, function, version string) error {
	steps, err := c.cfg.Steps.ListSteps(ctx, c.cfg.PK, c.cfg.OpID)
	if err != nil {
		return fmt.Errorf("alias: read the ledger: %w", err)
	}
	want := preflightDesiredOf(function, version)
	for _, s := range steps {
		if s.Kind != kindPreflight || s.Status != model.StepConfirmed || s.Desired != want {
			continue
		}
		var r struct {
			Healthcheck string `json:"healthcheck"`
		}
		if json.Unmarshal([]byte(s.Result), &r) == nil && r.Healthcheck == "passed" {
			return nil
		}
	}
	return fmt.Errorf("%w (version %s)", ErrNotCleared, version)
}

// MoveAlias runs one UPDATE_ALIAS. Everything that can refuse the move runs before
// the engine writes anything. See the package documentation.
func (c *Controller) MoveAlias(ctx context.Context, m Move) (engine.Result, error) {
	ctx = ratelimit.WithPhase(ctx, "move")
	if m.Rollback {
		return engine.Result{}, fmt.Errorf("%w: rollback is not a public move, use RollbackAlias", ErrInvalidMove)
	}
	return c.move(ctx, m)
}

// RollbackAlias restores the previous version at 100% with the only step allowed
// after a FAILED one. The destination is the Baseline's blue version or, when the
// caller lost the Baseline, the origin of a CONFIRMED UPDATE_ALIAS of this function
// and alias that moved TO p.Version in the ledger. Nothing else is accepted.
func (c *Controller) RollbackAlias(ctx context.Context, p Params, b Baseline) (engine.Result, error) {
	ctx = ratelimit.WithPhase(ctx, "rollback")
	dest := b.BlueVersion
	if dest == "" {
		var err error
		if dest, err = c.originOf(ctx, p.Function, p.Alias, p.Version); err != nil {
			return engine.Result{}, err
		}
	}
	if dest == "" || p.Version == "" || dest == p.Version {
		return engine.Result{}, fmt.Errorf("%w: there is no previous version to restore", ErrInvalidMove)
	}
	return c.move(ctx, Move{
		Function: p.Function, Alias: p.Alias, Version: dest, GreenPercent: 100, From: p.Version, Rollback: true,
	})
}

// originOf returns the version the alias moved away from in the first CONFIRMED
// UPDATE_ALIAS of this function and alias whose target is version.
func (c *Controller) originOf(ctx context.Context, function, aliasName, version string) (string, error) {
	steps, err := c.cfg.Steps.ListSteps(ctx, c.cfg.PK, c.cfg.OpID)
	if err != nil {
		return "", fmt.Errorf("alias: read the ledger: %w", err)
	}
	for _, s := range steps {
		if s.Kind != kindAlias || s.Status != model.StepConfirmed {
			continue
		}
		var d moveDesired
		if json.Unmarshal([]byte(s.Desired), &d) == nil && d.Function == function && d.Alias == aliasName && d.Version == version && d.From != "" && d.From != version {
			return d.From, nil
		}
	}
	return "", fmt.Errorf("%w: the ledger has no confirmed move to version %s, there is nothing to restore", ErrInvalidMove, version)
}

func (c *Controller) move(ctx context.Context, m Move) (engine.Result, error) {
	if err := m.check(); err != nil {
		return engine.Result{}, err
	}
	if !m.Rollback && !m.NoHealthcheck {
		if err := c.cleared(ctx, m.Function, m.Version); err != nil {
			return engine.Result{}, err
		}
	}
	// The target is the desired version: it exists and is the one asked for.
	fn, err := c.cfg.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(m.Function), Qualifier: aws.String(m.Version)})
	if err != nil {
		var nf *lambdatypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return engine.Result{}, fmt.Errorf("%w: version %s of %s does not exist", ErrVersionMismatch, m.Version, m.Function)
		}
		return engine.Result{}, fmt.Errorf("reading version %s: %w", m.Version, err)
	}
	if fn.Configuration == nil || aws.ToString(fn.Configuration.Version) != m.Version ||
		(m.CodeSha256 != "" && aws.ToString(fn.Configuration.CodeSha256) != m.CodeSha256) {
		return engine.Result{}, fmt.Errorf("%w: version %s of %s", ErrVersionMismatch, m.Version, m.Function)
	}
	cur, exists, err := c.moveStart(ctx, m)
	if err != nil {
		return engine.Result{}, fmt.Errorf("reading alias: %w", err)
	}
	switch {
	case !exists && m.From != "":
		return engine.Result{}, fmt.Errorf("%w: alias %s does not exist", ErrAliasDrift, m.Alias)
	case exists && m.From != "" && !m.fromIsLive(cur):
		return engine.Result{}, fmt.Errorf("%w: alias %s serves %s, not %s", ErrAliasDrift, m.Alias, cur.version, m.From)
	case exists && !m.matches(cur) && cur.version != m.From && cur.version != m.Version:
		return engine.Result{}, fmt.Errorf("%w: alias %s points to %s, expected %s", ErrAliasDrift, m.Alias, cur.version, m.From)
	case exists && m.From == "" && !m.matches(cur):
		return engine.Result{}, fmt.Errorf("%w: alias %s already exists", ErrAliasDrift, m.Alias)
	}
	res, err := c.cfg.Engine.Run(ctx, engine.Spec{
		Kind: kindAlias, Function: m.Function, AfterFailed: m.Rollback,
		Desired: canonical(moveDesired{Alias: m.Alias, Blue: m.Blue, From: m.From, Function: m.Function, GreenPercent: m.GreenPercent, Version: m.Version}),
		Call: func(ctx context.Context) (string, error) {
			telemetry.Annotate(ctx, telemetry.LambdaVersion(m.Version))
			if !exists {
				out, err := c.cfg.Lambda.CreateAlias(ctx, &lambda.CreateAliasInput{
					FunctionName: aws.String(m.Function), Name: aws.String(m.Alias), FunctionVersion: aws.String(m.Version),
				})
				if err == nil {
					telemetry.Annotate(ctx, telemetry.LambdaRevisionAfter(aws.ToString(out.RevisionId)))
				}
				return moveResult(m), err
			}
			return moveResult(m), c.updateAlias(ctx, m, cur)
		},
		Verify: func(ctx context.Context) (bool, string, error) {
			now, ok, err := c.getAlias(ctx, m.Function, m.Alias)
			if err != nil {
				return false, "", err
			}
			if ok && m.matches(now) {
				return true, moveResult(m), nil
			}
			return false, "", nil
		},
	})
	if err == nil && !m.Rollback && m.GreenPercent == 100 {
		telemetry.AliasAtHundred(ctx) // the deploy is live when the last one gets here
	}
	return res, err
}

// maxMoveAttempts bounds the UpdateAlias calls of one move: the first plus the
// resends after a 412 that left the routing as we read it.
const maxMoveAttempts = 3

// updateAlias sends the UpdateAlias of a move with the RevisionId of cur. A 412
// whose cause is only a new alias RevisionId is resent with the new one, at most
// maxMoveAttempts calls in all, no wait: provisioned concurrency finishing its
// re-provisioning changes the RevisionId of the alias without touching its routing,
// and it can do so between our GetAlias and this call. Before each resend the alias
// is read again and the call goes ahead only when its version and weights are
// exactly the ones cur had: someone else moved it (or it already is where we want
// it) and the 412 is returned as it is, for the engine to verify, never resent
// over a foreign change. The attempts run out with the last 412. The Guard runs
// right before every attempt after the first (the engine runs it before the first).
func (c *Controller) updateAlias(ctx context.Context, m Move, cur aliasState) error {
	state := cur
	for attempt := 1; ; attempt++ {
		telemetry.Annotate(ctx, telemetry.LambdaRevisionBefore(state.revision))
		in := &lambda.UpdateAliasInput{
			FunctionName: aws.String(m.Function), Name: aws.String(m.Alias), FunctionVersion: aws.String(m.Version),
			RevisionId:    aws.String(state.revision),
			RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{}},
		}
		if m.GreenPercent < 100 {
			in.RoutingConfig.AdditionalVersionWeights[m.Blue] = float64(100-m.GreenPercent) / 100
		}
		out, err := c.cfg.Lambda.UpdateAlias(ctx, in)
		if err == nil {
			telemetry.Annotate(ctx, telemetry.LambdaRevisionAfter(aws.ToString(out.RevisionId)))
			c.remember(m, out)
			return nil
		}
		var stale *lambdatypes.PreconditionFailedException
		if attempt >= maxMoveAttempts || !errors.As(err, &stale) {
			return err
		}
		now, ok, rerr := c.getAlias(ctx, m.Function, m.Alias)
		if rerr != nil || !ok || now.revision == state.revision || !(cur.sameRouting(now) || now.ownTransition(m)) {
			return err
		}
		if gerr := c.cfg.Engine.GuardCall(); gerr != nil {
			return gerr
		}
		state = now
	}
}

// ownTransition: the alias serves the target of this move with weights on the version it left (From,
// or Blue for a partial move), which is what AWS shows while it re-provisions the move. Those reads come
// from this move, not from a change of someone else, so a 412 that follows them is resent.
func (a aliasState) ownTransition(m Move) bool {
	if a.version != m.Version || len(a.weights) == 0 {
		return false
	}
	for v := range a.weights {
		if v != m.From && (m.Blue == "" || v != m.Blue) {
			return false
		}
	}
	return true
}

func moveResult(m Move) string {
	return canonical(struct {
		GreenPercent int    `json:"greenPercent"`
		Version      string `json:"version"`
	}{m.GreenPercent, m.Version})
}

type stageDesired struct {
	Alias    string `json:"alias"`
	Function string `json:"function"`
	Kind     string `json:"kind"`
	Version  string `json:"version"`
}

// ValidateStage is the VALIDATE_STAGE step, run after each traffic shift: the
// healthcheck through the alias and on the new version, a wait of `wait` (the
// poll of the step, with the injected clock) and, then, the error rate of the new
// version against the policy:
//
//   - low traffic: any error of the new version fails;
//   - with traffic: no datapoints, or an error rate above the threshold, fails;
//   - CloudWatch that cannot be read fails (ErrValidation): it is not approved blind.
func (c *Controller) ValidateStage(ctx context.Context, p Params, b Baseline, wait time.Duration) (err error) {
	info := c.trafficInfo(b)
	end, finish := startValidation(ctx, &info, &err, true)
	defer telemetry.EndWith(end, &err)()
	defer finish()
	_, err = c.cfg.Engine.Run(ctx, engine.Spec{
		Kind: kindStage, Function: p.Function,
		Desired: canonical(stageDesired{Alias: p.Alias, Function: p.Function, Kind: "stage", Version: p.Version}),
		Call: func(ctx context.Context) (string, error) {
			telemetry.Annotate(ctx, telemetry.LambdaVersion(p.Version))
			// bluegreen.checkStepHealth: the alias and the new version. A throttled
			// Invoke here is returned as it is: the engine repeats the call, which
			// has not waited yet.
			if p.Health.Enabled {
				if err := c.healthcheck(ctx, p, p.Alias, &info, true); err != nil {
					return "", err
				}
				if err := c.healthcheck(ctx, p, p.Version, &info, true); err != nil {
					return "", err
				}
			}
			if err := c.waitAndCheck(ctx, p, wait, &info); err != nil {
				return "", err
			}
			return c.judge(ctx, p, b, &info)
		},
	})
	return err
}

// waitAndCheck is deployer.waitAndCheckDelay: one alias healthcheck right away
// and then one per healthCheckInterval while real traffic supplies the signal,
// until `wait` has passed. The sleeps use the injected clock and respect ctx.
// From here on a throttled Invoke counts as a failed healthcheck: repeating the
// call would repeat the whole wait.
func (c *Controller) waitAndCheck(ctx context.Context, p Params, wait time.Duration, info *telemetry.ValidationInfo) (err error) {
	if wait <= 0 {
		return nil
	}
	wctx, endWait := engine.StartWait(ctx)
	polls := int64(0)
	defer func() { endWait(polls, err) }()
	if p.Health.Enabled {
		if err = c.healthcheck(wctx, p, p.Alias, info, false); err != nil {
			return err
		}
	}
	for elapsed := time.Duration(0); elapsed < wait; {
		slice := min(healthCheckInterval, wait-elapsed)
		if err = engine.SleepOrStop(wctx, c.cfg.Clock, c.cfg.Stopper, slice); err != nil {
			return err
		}
		telemetry.PingWait(wctx, slice)
		polls++
		elapsed += slice
		if p.Health.Enabled && elapsed < wait {
			if err = c.healthcheck(wctx, p, p.Alias, info, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// judge applies the policy of deployer.rolloutFailed to the new version.
func (c *Controller) judge(ctx context.Context, p Params, b Baseline, info *telemetry.ValidationInfo) (string, error) {
	m, err := c.metrics(ctx, p.Function, p.Alias, p.Version)
	if err != nil {
		info.CloudWatchError = true
		return "", &ValidationError{Function: p.Function, Version: p.Version, Reason: "CloudWatch cannot be read; real traffic is not approved blind", Kind: ValidationCloudWatch, Cause: err}
	}
	return c.decide(p, b, m, info)
}

// decide applies the policy of deployer.rolloutFailed to the measured window of the new version.
func (c *Controller) decide(p Params, b Baseline, m metrics, info *telemetry.ValidationInfo) (string, error) {
	cfg := c.cfg.Rollout
	info.Invocations = int64(m.Invocations)
	rate := 0.0
	if m.Invocations > 0 {
		rate = m.Errors / m.Invocations
	}
	info.ErrorRate = rate
	low := b.Traffic == telemetry.TrafficLow
	var reason string
	kind := ValidationErrors
	switch {
	case low && m.Errors > 0:
		reason = fmt.Sprintf("green had %.0f errors with low traffic", m.Errors)
	case !low && m.Datapoints == 0:
		reason, kind = "no invocation datapoints for green", ValidationNoData
	case !low && rate > cfg.ErrorRateThreshold:
		reason = fmt.Sprintf("green error rate %.4f exceeded policy (errors=%.0f invocations=%.0f)", rate, m.Errors, m.Invocations)
	}
	if reason != "" {
		ve := &ValidationError{Function: p.Function, Version: p.Version, Reason: reason, Kind: kind}
		if kind == ValidationErrors && !low {
			ve.ErrorRate, ve.Threshold = rate, cfg.ErrorRateThreshold
		}
		return "", ve
	}
	return canonical(struct {
		Decision    string `json:"decision"`
		Errors      int64  `json:"errors"`
		Invocations int64  `json:"invocations"`
	}{"promote", int64(m.Errors), int64(m.Invocations)}), nil
}

// decideCumulative is the judgment of a stage of a progressive plan from a CUMULATIVE read (the new version since the first
// stage's move, partial buckets included, with the complete buckets split out):
//
//   - a function judged by the healthcheck only (low traffic): any error of the new version fails;
//   - a function with traffic whose complete buckets already hold the minimum invocations: the cumulative error RATE across
//     every stage so far (partial buckets included) fails when it exceeds the threshold AND is more than double the old
//     version's rate over the same range (the threshold alone when the old version has no data there);
//   - a function with traffic that has not reached it yet (the rate cannot be judged): it is judged as low traffic, by
//     the healthcheck and any error. Having no data is not a failure at a stage; at the cap of the bake (Final) it is.
func (c *Controller) decideCumulative(p Params, b Baseline, w WindowRead, info *telemetry.ValidationInfo) (string, error) {
	cfg := c.cfg.Rollout
	info.Invocations = int64(w.Invocations)
	if w.Invocations > 0 {
		info.ErrorRate = w.Errors / w.Invocations
	}
	var ratef, thrf float64 // set when the rate decides
	fail := func(reason string) (string, error) {
		kind := ValidationErrors
		if w.Final && w.Datapoints == 0 {
			kind = ValidationNoData
		} else if w.Final { // every stage before passed: the errors showed up with all the traffic on the new version
			reason = "errors started at 100%: " + reason
		}
		ve := &ValidationError{Function: p.Function, Version: p.Version, Reason: reason, Kind: kind, ErrorRate: ratef, Threshold: thrf}
		if kind == ValidationNoData && w.Hold > 0 {
			ve.Waited, ve.WaitKind = w.Hold, "bake"
			if w.Grace {
				ve.WaitKind = "grace"
			}
		}
		return "", ve
	}
	switch low, judgeable := b.Traffic == telemetry.TrafficLow, w.Judgeable(); {
	case low && w.Errors > 0:
		return fail(fmt.Sprintf("green had %.0f errors with low traffic", w.Errors))
	case low:
	case !w.Final && w.Datapoints == 0:
		// Not one datapoint of the new version yet and this is not the cap: CloudWatch may not have ingested it (Lambda metrics
		// arrive 1-2 minutes late). The healthcheck of the step already passed and decides; the trace says so.
		info.Decision = telemetry.DecisionInsufficientData
		return canonical(struct {
			Decision string `json:"decision"`
			Judge    string `json:"judge"`
		}{"promote", "healthcheck"}), nil
	case w.Final && w.Datapoints == 0:
		// The cap of the bake with traffic and not one datapoint of the new version since the first stage's move.
		return fail(noDataReason(b, w))
	case judgeable:
		// Judgeable: the rate is the cumulative one of the whole read (partial buckets too, so a burst in the last minute is
		// seen; the completeness only decides WHEN a rate can be judged). It fails only when it exceeds the threshold AND is
		// more than double the old version's rate over the same range (the threshold alone when the old one has no data).
		if w.RateFails(cfg.ErrorRateThreshold) {
			ratef, thrf = info.ErrorRate, cfg.ErrorRateThreshold
			return fail(fmt.Sprintf("green error rate %.4f exceeded policy over the stages so far and more than double blue's (errors=%.0f invocations=%.0f; blue errors=%.0f invocations=%.0f)",
				info.ErrorRate, w.Errors, w.Invocations, w.BlueErrors, w.BlueInvocations))
		}
	case w.Errors > 0:
		return fail(fmt.Sprintf("green had %.0f errors before its error rate could be judged (%.0f of %.0f minimum invocations in complete buckets)", w.Errors, w.CompleteInvocations, w.Min))
	}
	return canonical(struct {
		Decision    string `json:"decision"`
		Errors      int64  `json:"errors"`
		Invocations int64  `json:"invocations"`
	}{"promote", int64(w.Errors), int64(w.Invocations)}), nil
}

// ValidateService is the VALIDATE_SERVICE step: the healthcheck through the alias,
// on whatever version it points to now. It closes a rollout and a rollback.
func (c *Controller) ValidateService(ctx context.Context, p Params, b Baseline) (err error) {
	info := c.trafficInfo(b)
	end, finish := startValidation(ctx, &info, &err, true)
	defer telemetry.EndWith(end, &err)()
	defer finish()
	_, err = c.cfg.Engine.Run(ctx, engine.Spec{
		Kind: kindService, Function: p.Function,
		Desired: canonical(stageDesired{Alias: p.Alias, Function: p.Function, Kind: "service"}),
		Call: func(ctx context.Context) (string, error) {
			if !p.Health.Enabled {
				return `{"healthcheck":"skipped"}`, nil
			}
			// A throttled ping is sent again in place (passThrottle false), so the engine never repeats the
			// step and the pings that passed.
			for range aliasHealthPings {
				if err := c.healthcheck(ctx, p, p.Alias, &info, false); err != nil {
					return "", err
				}
			}
			return `{"healthcheck":"passed"}`, nil
		},
	})
	return err
}

// validateRestored is the VALIDATE_SERVICE that follows a restore (owner decision, lenient after a rollback): the
// restored version is the OLD one, whose code may not support the ping (an HTTP handler that answers 404 to it). A
// non-2xx status or a response that is not an HTTP response is "unverifiable": the step is CONFIRMED with
// {"healthcheck":"unverifiable","status":N} and the restore stands. A function error, an invocation that fails or a
// timeout still fail. The forward VALIDATE_SERVICE stays strict, and an unverifiable row is not a passed one (X5
// and X8 never delete behind it).
func (c *Controller) validateRestored(ctx context.Context, p Params, b Baseline) (err error) {
	info := c.trafficInfo(b)
	end, finish := startValidation(ctx, &info, &err, true)
	defer telemetry.EndWith(end, &err)()
	defer finish()
	_, err = c.cfg.Engine.Run(ctx, engine.Spec{
		Kind: kindService, Function: p.Function,
		Desired: canonical(stageDesired{Alias: p.Alias, Function: p.Function, Kind: "service"}),
		Call: func(ctx context.Context) (string, error) {
			if !p.Health.Enabled {
				return `{"healthcheck":"skipped"}`, nil
			}
			for range aliasHealthPings {
				herr := c.healthcheck(ctx, p, p.Alias, &info, false)
				var he *HealthcheckError
				switch {
				case herr == nil:
				case errors.As(herr, &he) && he.HTTPRule():
					return canonical(struct {
						Healthcheck string `json:"healthcheck"`
						Status      int    `json:"status"`
					}{"unverifiable", he.Status}), nil
				default:
					return "", herr
				}
			}
			return `{"healthcheck":"passed"}`, nil
		},
	})
	return err
}

// noDataReason is the message of a rollback for no data at the cap of the final hold. It cites the classification made BEFORE the
// deploy (the blue version had traffic then) and what was waited for, so it never reads as if blue had no traffic.
func noDataReason(b Baseline, w WindowRead) string {
	const head = "no invocation datapoints for green over the rollout"
	if b.WindowS <= 0 || w.Hold <= 0 {
		return fmt.Sprintf("%s (blue had %.0f invocations over the same range)", head, w.BlueInvocations)
	}
	wait := "bake"
	if w.Grace {
		wait = "grace"
	}
	return fmt.Sprintf("%s: blue had %d invocations in the %s before the deploy; the new version had none after a %d s %s",
		head, b.Invocations, seconds(b.WindowS), int64(w.Hold/time.Second), wait)
}

// seconds writes a span of seconds the way the messages do: "5 min" when it is whole minutes, "180 s" otherwise.
func seconds(n int64) string {
	if n >= 60 && n%60 == 0 {
		return fmt.Sprintf("%d min", n/60)
	}
	return fmt.Sprintf("%d s", n)
}
