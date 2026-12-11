package alias

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// healthClientContext flags the invocation as a health check, exactly as
// internal/deployer/bluegreen.go does (healthClientContext is unexported there,
// so the protocol string is repeated: the handler detects the ping with it).
var healthClientContext = base64.StdEncoding.EncodeToString([]byte(`{"custom":{"isHealth":"true"}}`))

// emptyHealthPayload is bluegreen's default event.
const emptyHealthPayload = `{}`

// aliasHealthPings is the literal 3 of deployer.checkAliasHealth(..., 3) used by
// the final checks of a new alias and of a direct flip; healthCheckInterval is
// deployer's unexported healthCheckInterval. Both are repeated here because
// bluegreen.go does not export them and must not be modified.
// maxInvokeAttempts bounds the in-place retry of a throttled Invoke during a wait: as many attempts
// as a throttled control plane read gets (ratelimit.ReadPolicy), so a throttle at the ping does not end
// a deploy the engine would have waited out.
//
// invokeThrottleBudget bounds the total wait of those retries: a Retry-After per attempt could otherwise
// add up to many minutes. A healthcheck still throttled after that is a failed healthcheck.
//
// pingGap spaces the consecutive pings of one function (ValidateService): the invocation of a function with
// a low reserved concurrency stays busy for a few hundred ms after it answers (the extensions of the runtime
// finish their work), and a second ping sent right away is throttled.
const (
	maxInvokeAttempts    = 12
	invokeThrottleBudget = time.Minute
	pingGap              = time.Second
	aliasHealthPings     = 3
	healthCheckInterval  = time.Minute
)

// Status values written when the function answered but the answer was not a
// status: they are the HTTP meaning of "the function crashed" and "the response
// was not an HTTP response".
const (
	statusFunctionError = 500
	statusBadResponse   = 502
)

// healthcheck invokes qualifier (a version number or the alias) synchronously
// and judges the answer like deployer.invokeHealth does. It is a read of the
// function's health, so it runs inside a step's Call, after Lease.Guard. The
// body of the answer is never put in an error: it can hold secrets.
//
// With passThrottle, throttling and conflicts are returned as they came so the
// engine retries the call; every other failure is a *HealthcheckError (a definite answer).
func (c *Controller) healthcheck(ctx context.Context, p Params, qualifier string, info *telemetry.ValidationInfo, passThrottle bool) error {
	err := c.invokeHealth(ctx, p, qualifier, info, passThrottle)
	var he *HealthcheckError
	if err == nil || errors.As(err, &he) { // a definite answer; a throttle or a cancel is not one
		telemetry.Health(ctx, err == nil)
	}
	return err
}

func (c *Controller) invokeHealth(ctx context.Context, p Params, qualifier string, info *telemetry.ValidationInfo, passThrottle bool) error {
	payload := p.Health.Payload
	if len(payload) == 0 {
		payload = []byte(emptyHealthPayload)
	}
	start := c.now()
	var out *lambda.InvokeOutput
	var err error
	var waited time.Duration
	for attempt := 1; ; attempt++ {
		out, err = c.cfg.Invoker.Invoke(ctx, &lambda.InvokeInput{
			FunctionName:   aws.String(p.Function),
			Qualifier:      aws.String(qualifier),
			InvocationType: lambdatypes.InvocationTypeRequestResponse,
			ClientContext:  aws.String(healthClientContext),
			Payload:        payload,
		})
		if err == nil || passThrottle || attempt >= maxInvokeAttempts || !isThrottle(err) {
			break
		}
		// In the wait the engine cannot repeat the call (it would repeat the whole
		// wait) and the client does not retry (RetryMaxAttempts=1): a bounded retry
		// in place, with the engine's backoff and the injected clock.
		wait := engine.Policy{}.Delay(attempt)
		if ra, ok := ratelimit.RetryAfter(err); ok {
			wait = max(wait, min(ra, time.Minute)) // what AWS asked for
		}
		if left := invokeThrottleBudget - waited; wait > left {
			wait = left
		}
		if wait <= 0 { // the budget is spent: the throttle stands
			break
		}
		if serr := c.cfg.Clock.Sleep(ctx, wait); serr != nil {
			return serr
		}
		waited += wait
	}
	if err != nil {
		switch {
		case telemetry.ClassifyError(err) == telemetry.ClassCanceled:
			return err
		case passThrottle && isThrottle(err):
			return err
		}
		return &HealthcheckError{Function: p.Function, Qualifier: qualifier, Reason: "invocation failed", Cause: err}
	}
	record := func(status int64) {
		info.HealthcheckStatus = status
		info.HealthcheckLatencyMS = c.now().Sub(start).Milliseconds()
	}
	if aws.ToString(out.FunctionError) != "" {
		record(statusFunctionError)
		return &HealthcheckError{Function: p.Function, Qualifier: qualifier, Reason: "function error " + aws.ToString(out.FunctionError)}
	}
	if !p.Health.RequireHTTPStatus {
		record(int64(out.StatusCode))
		return nil
	}
	var resp struct {
		StatusCode int `json:"statusCode"`
	}
	if jerr := json.Unmarshal(out.Payload, &resp); jerr != nil {
		record(statusBadResponse)
		return &HealthcheckError{Function: p.Function, Qualifier: qualifier, Reason: "response is not an HTTP response", NotHTTP: true}
	}
	record(int64(resp.StatusCode))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HealthcheckError{Function: p.Function, Qualifier: qualifier, Reason: "HTTP status " + strconv.Itoa(resp.StatusCode), Status: resp.StatusCode, StatusRule: true}
	}
	return nil
}

// metrics is the CloudWatch read of deployer.metrics: the same namespace,
// dimensions, statistic and window rule.
type metrics struct {
	Errors      float64
	Invocations float64
	Datapoints  int // of Invocations
}

func (c *Controller) metrics(ctx context.Context, function, alias, version string) (metrics, error) {
	window, delay := c.cfg.Rollout.EvaluationWindow, c.cfg.Rollout.MetricsDelay
	end := c.now().UTC().Add(-delay)
	start := end.Add(-window)
	period := max(int32(window/time.Second), 60)
	dims := metricDimensions(function, alias, version)
	read := func(name string) (float64, int, error) {
		out, err := c.cfg.Metrics.GetMetricStatistics(ctx, metricQuery(name, dims, start, end, period))
		if err != nil {
			return 0, 0, err
		}
		var total float64
		for _, dp := range out.Datapoints {
			if dp.Sum != nil {
				total += *dp.Sum
			}
		}
		return total, len(out.Datapoints), nil
	}
	errs, _, err := read("Errors")
	if err != nil {
		return metrics{}, errors.Join(errors.New("reading Lambda Errors"), err)
	}
	inv, dps, err := read("Invocations")
	if err != nil {
		return metrics{}, errors.Join(errors.New("reading Lambda Invocations"), err)
	}
	return metrics{Errors: errs, Invocations: inv, Datapoints: dps}, nil
}

func isThrottle(err error) bool {
	c := telemetry.ClassifyError(err)
	return c == telemetry.ClassThrottle || c == telemetry.ClassConflict
}
