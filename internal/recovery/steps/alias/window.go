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
	// Blue, when set, is the old version: a cumulative read also sums ITS errors and invocations over the same range (the
	// comparison of the error rate of the new version with the old one). The same batched call carries both.
	Blue string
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
	// Cumulative marks a read of a progressive plan: Errors, Invocations and Datapoints are the new version's totals since
	// the first stage's move (partial buckets included), and the Complete fields the totals of the buckets that are
	// complete (all of them when the read was not told which are).
	Cumulative bool
	// Final marks the last read of the bake: the cap of the hold, so a function with traffic that still shows no datapoint fails.
	Final bool
	// Hold is how long the final hold lasted at most, and Grace says it was the strict data grace (otherwise the bake): the
	// message of a rollback for no data says what was waited for.
	Hold                time.Duration
	Grace               bool
	CompleteErrors      float64
	CompleteInvocations float64
	CompleteDatapoints  int
	// BlueErrors, BlueInvocations and BlueDatapoints are the old version's totals over the same cumulative range (zero
	// datapoints: the old version has no data there, and the threshold alone judges).
	BlueErrors, BlueInvocations float64
	BlueDatapoints              int
}

// Judgeable is true when the error RATE of a cumulative read can be judged: the complete buckets hold at least Min
// invocations (and some datapoint). Before that only the errors counted so far say anything, and any error is a failure.
func (w WindowRead) Judgeable() bool {
	return w.CompleteDatapoints > 0 && w.CompleteInvocations >= w.Min
}

// ReadWindow reads the Errors and Invocations of the new version of every function for the evaluation window that
// ends `delay` ago, with ONE GetMetricData for up to MaxFunctionsPerCall functions (several calls above that).
// It writes no step. A read that fails fails the whole window: real traffic is not approved blind.
func (c *Controller) ReadWindow(ctx context.Context, aliasName string, qs []WindowQuery) (map[string]WindowRead, error) {
	window, delay := c.cfg.Rollout.EvaluationWindow, c.cfg.Rollout.MetricsDelay
	end := c.now().UTC().Add(-delay)
	return c.readRange(ctx, aliasName, qs, end.Add(-window), end, max(int32(window/time.Second), 60), time.Time{})
}

// ReadCumulative is the poll of a stage hold of a progressive plan: the Errors and Invocations of the new version of every
// function (and of the old one, when the query names it) from `since` (the first stage's move) to `now`, with ONE
// GetMetricData for up to MaxFunctionsPerCall functions. No metrics delay is subtracted: the point of polling is to see the
// datapoints as soon as CloudWatch ingests them. The start is floored to the minute (the granularity of Lambda metrics). A
// Metrics without GetMetricData falls back to ReadWindow's per-function read. Besides the totals it splits out the
// buckets that are complete, those that START at or before completeThrough (the ingestion latency of a complete bucket
// before now). A zero completeThrough counts every bucket as complete (the relaxed stages). A Metrics without
// GetMetricData has no timestamps here: its read counts as complete.
func (c *Controller) ReadCumulative(ctx context.Context, aliasName string, qs []WindowQuery, since, now, completeThrough time.Time) (map[string]WindowRead, error) {
	out, err := c.readRange(ctx, aliasName, qs, since.UTC().Truncate(time.Minute), now.UTC(), 60, completeThrough.UTC())
	if err != nil {
		return nil, err
	}
	for k, w := range out {
		w.Cumulative = true
		out[k] = w
	}
	return out, nil
}

func (c *Controller) readRange(ctx context.Context, aliasName string, qs []WindowQuery, start, end time.Time, period int32, completeThrough time.Time) (map[string]WindowRead, error) {
	perCall := MaxFunctionsPerCall
	for _, q := range qs {
		if q.Blue != "" {
			perCall = MaxFunctionsPerCall / 2 // four queries per function: the new version and the old one
			break
		}
	}
	out := make(map[string]WindowRead, len(qs))
	bm, batched := c.cfg.Metrics.(BatchMetrics)
	if !batched {
		for _, q := range qs {
			m, err := c.metrics(ctx, q.Function, aliasName, q.Version)
			if err != nil {
				return nil, err
			}
			out[q.Function] = WindowRead{Errors: m.Errors, Invocations: m.Invocations, Datapoints: m.Datapoints,
				CompleteErrors: m.Errors, CompleteInvocations: m.Invocations, CompleteDatapoints: m.Datapoints}
		}
		return out, nil
	}
	for lo := 0; lo < len(qs); lo += perCall {
		chunk := qs[lo:min(lo+perCall, len(qs))]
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
			if q.Blue == "" {
				continue
			}
			bdims := metricDimensions(q.Function, aliasName, q.Blue)
			for _, name := range []string{"Errors", "Invocations"} {
				in.MetricDataQueries = append(in.MetricDataQueries, cwtypes.MetricDataQuery{
					Id: aws.String("b" + queryID(name, i)), ReturnData: aws.Bool(true),
					MetricStat: &cwtypes.MetricStat{
						Metric: &cwtypes.Metric{Namespace: aws.String("AWS/Lambda"), MetricName: aws.String(name), Dimensions: bdims},
						Period: aws.Int32(period), Stat: aws.String("Sum"),
					},
				})
			}
		}
		sums, counts := map[string]float64{}, map[string]int{}
		complete, completeCounts := map[string]float64{}, map[string]int{}
		for {
			res, err := bm.GetMetricData(ctx, in)
			if err != nil {
				return nil, errors.Join(errors.New("reading Lambda metrics (GetMetricData)"), err)
			}
			for _, r := range res.MetricDataResults {
				id := aws.ToString(r.Id)
				for i, v := range r.Values {
					sums[id] += v
					// A bucket is complete when it starts at or before completeThrough; without a cutoff, or without its
					// timestamp, it counts as complete.
					if completeThrough.IsZero() || i >= len(r.Timestamps) || !r.Timestamps[i].After(completeThrough) {
						complete[id] += v
						completeCounts[id]++
					}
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
				CompleteErrors: complete[queryID("Errors", i)], CompleteInvocations: complete[queryID("Invocations", i)],
				CompleteDatapoints: completeCounts[queryID("Invocations", i)],
				BlueErrors:         sums["b"+queryID("Errors", i)], BlueInvocations: sums["b"+queryID("Invocations", i)],
				BlueDatapoints: counts["b"+queryID("Invocations", i)],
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
			if w.Cumulative {
				return c.decideCumulative(p, b, *w, &info)
			}
			if w.Min > 0 && w.Datapoints > 0 && w.Invocations < w.Min {
				return "", &ValidationError{Function: p.Function, Version: p.Version, Reason: fmt.Sprintf(
					"inconclusive: only %.0f of the %.0f minimum invocations of green after the hold (a strict stage fails closed)", w.Invocations, w.Min), Kind: ValidationInconclusive}
			}
			return c.decide(p, b, metrics{Errors: w.Errors, Invocations: w.Invocations, Datapoints: w.Datapoints}, &info)
		},
	})
	return err
}

// RateFails is the error-rate verdict of a cumulative read whose rate can be judged: the cumulative rate of the new version
// exceeds the threshold AND is more than double the old version's rate over the same range. With no data of the old version
// there, the threshold alone judges.
func (w WindowRead) RateFails(errorThreshold float64) bool {
	if w.Invocations <= 0 {
		return false
	}
	rate := w.Errors / w.Invocations
	if rate <= errorThreshold {
		return false
	}
	if w.BlueDatapoints > 0 && w.BlueInvocations > 0 {
		return rate > 2*(w.BlueErrors/w.BlueInvocations)
	}
	return true
}

// Failing is true when a cumulative read already condemns the new version of a function (the verdict decideCumulative gives
// at the VALIDATE_STAGE row, known early so a hold ends at once): a function judged by the healthcheck only, or one that has
// not reached the minimum invocations yet, fails on any error; a function whose rate can be judged fails on RateFails.
func (w WindowRead) Failing(low bool, errorThreshold float64) bool {
	switch {
	case low:
		return w.Errors > 0
	case w.Judgeable():
		return w.RateFails(errorThreshold)
	}
	return w.Errors > 0
}
