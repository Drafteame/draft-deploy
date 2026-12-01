package alias

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// BatchMetrics is the batched CloudWatch read of the shared window (design 4.4): up to 500 queries per
// call. *cloudwatch.Client satisfies it. A Metrics that does not (a test double) is read function by function.
type BatchMetrics interface {
	GetMetricData(ctx context.Context, in *cloudwatch.GetMetricDataInput, opts ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error)
}

// MaxFunctionsPerCall is how many functions one GetMetricData carries: two queries each, 500 per call.
const MaxFunctionsPerCall = 250

// WindowQuery is one function of the shared window: its new version is the ExecutedVersion measured.
type WindowQuery struct {
	Function string
	Version  string
}

// WindowRead is what the window measured for one function.
type WindowRead struct {
	Errors      float64
	Invocations float64
	Datapoints  int // of Invocations
	// Min, when positive, is the number of invocations of the new version the judgment requires (the stage hold's
	// minInvocations). A read with datapoints but fewer invocations does not pass: it is the cap of a strict stage
	// expiring without enough data. Zero keeps the old rule (the error rate alone).
	Min float64
}

// ReadWindow reads the Errors and Invocations of the new version of every function for the evaluation window that
// ends `delay` ago, with ONE GetMetricData for up to MaxFunctionsPerCall functions (several calls above that).
// It writes no step. A read that fails fails the whole window: real traffic is not approved blind.
func (c *Controller) ReadWindow(ctx context.Context, aliasName string, qs []WindowQuery) (map[string]WindowRead, error) {
	window, delay := c.cfg.Rollout.EvaluationWindow, c.cfg.Rollout.MetricsDelay
	end := c.now().UTC().Add(-delay)
	return c.readRange(ctx, aliasName, qs, end.Add(-window), end, max(int32(window/time.Second), 60))
}

// ReadSince is the poll of the canary hold: the Errors and Invocations of the new version of every function from
// `since` (the alias move) to `now`, with ONE GetMetricData for up to MaxFunctionsPerCall functions. No metrics delay is
// subtracted: the point of polling is to see the datapoints as soon as CloudWatch ingests them, whatever its latency. The
// start is floored to the minute (the granularity of Lambda metrics). A Metrics without GetMetricData falls back to
// ReadWindow's per-function read.
func (c *Controller) ReadSince(ctx context.Context, aliasName string, qs []WindowQuery, since, now time.Time) (map[string]WindowRead, error) {
	return c.readRange(ctx, aliasName, qs, since.UTC().Truncate(time.Minute), now.UTC(), 60)
}

func (c *Controller) readRange(ctx context.Context, aliasName string, qs []WindowQuery, start, end time.Time, period int32) (map[string]WindowRead, error) {
	out := make(map[string]WindowRead, len(qs))
	bm, batched := c.cfg.Metrics.(BatchMetrics)
	if !batched {
		for _, q := range qs {
			m, err := c.metrics(ctx, q.Function, aliasName, q.Version)
			if err != nil {
				return nil, err
			}
			out[q.Function] = WindowRead{Errors: m.Errors, Invocations: m.Invocations, Datapoints: m.Datapoints}
		}
		return out, nil
	}
	for lo := 0; lo < len(qs); lo += MaxFunctionsPerCall {
		chunk := qs[lo:min(lo+MaxFunctionsPerCall, len(qs))]
		in := &cloudwatch.GetMetricDataInput{StartTime: aws.Time(start), EndTime: aws.Time(end)}
		for i, q := range chunk {
			dims := metricDimensions(q.Function, aliasName, q.Version)
			for _, name := range []string{"Errors", "Invocations"} {
				in.MetricDataQueries = append(in.MetricDataQueries, cwtypes.MetricDataQuery{
					Id: aws.String(queryID(name, i)), ReturnData: aws.Bool(true),
					MetricStat: &cwtypes.MetricStat{
						Metric: &cwtypes.Metric{Namespace: aws.String("AWS/Lambda"), MetricName: aws.String(name), Dimensions: dims},
						Period: aws.Int32(period), Stat: aws.String("Sum"),
					},
				})
			}
		}
		sums, counts := map[string]float64{}, map[string]int{}
		for {
			res, err := bm.GetMetricData(ctx, in)
			if err != nil {
				return nil, errors.Join(errors.New("reading Lambda metrics (GetMetricData)"), err)
			}
			for _, r := range res.MetricDataResults {
				id := aws.ToString(r.Id)
				for _, v := range r.Values {
					sums[id] += v
				}
				counts[id] += len(r.Values)
			}
			if res.NextToken == nil || *res.NextToken == "" {
				break
			}
			in.NextToken = res.NextToken
		}
		for i, q := range chunk {
			out[q.Function] = WindowRead{
				Errors: sums[queryID("Errors", i)], Invocations: sums[queryID("Invocations", i)], Datapoints: counts[queryID("Invocations", i)],
			}
		}
	}
	return out, nil
}

func queryID(name string, i int) string {
	if name == "Errors" {
		return "e" + strconv.Itoa(i)
	}
	return "i" + strconv.Itoa(i)
}

// ValidateStageFromWindow is the VALIDATE_STAGE row of ONE function in a stage whose hold and metrics window are
// shared by the whole service (nothing here waits): the healthcheck of the NEW version by qualifier (never the weighted
// alias: at a split 90 percent of the pings would hit the old version) and the judgment of the window the caller read.
// w nil is a function judged by the healthcheck only (low traffic): any failed ping fails it, and nothing else does.
func (c *Controller) ValidateStageFromWindow(ctx context.Context, p Params, b Baseline, w *WindowRead) (err error) {
	info := c.trafficInfo(b)
	end, finish := startValidation(ctx, &info, &err, true)
	defer telemetry.EndWith(end, &err)()
	defer finish()
	_, err = c.cfg.Engine.Run(ctx, engine.Spec{
		Kind: kindStage, Function: p.Function,
		Desired: canonical(stageDesired{Alias: p.Alias, Function: p.Function, Kind: "stage", Version: p.Version}),
		Call: func(ctx context.Context) (string, error) {
			telemetry.Annotate(ctx, telemetry.LambdaVersion(p.Version))
			if p.Health.Enabled {
				if err := c.healthcheck(ctx, p, p.Version, &info, true); err != nil {
					return "", err
				}
			}
			if w == nil {
				return canonical(struct {
					Decision string `json:"decision"`
					Judge    string `json:"judge"`
				}{"promote", "healthcheck"}), nil
			}
			if w.Min > 0 && w.Datapoints > 0 && w.Invocations < w.Min {
				return "", &ValidationError{Function: p.Function, Version: p.Version, Reason: fmt.Sprintf(
					"inconclusive: only %.0f of the %.0f minimum invocations of green after the hold (a strict stage fails closed)", w.Invocations, w.Min)}
			}
			return c.decide(p, b, metrics{Errors: w.Errors, Invocations: w.Invocations, Datapoints: w.Datapoints}, &info)
		},
	})
	return err
}
