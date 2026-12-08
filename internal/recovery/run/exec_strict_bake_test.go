package run

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// A strict plan bakes StrictDefaultBake after the 100% when a function had traffic. The bake is the one hold after the 100%: it
// replaces the data grace (no second wait), shows in the trace as deploy.stage bake=true, and leaves the final check.

// errorsAfter makes the new version of every function show errors only from the poll `after` on (the 100% bake, in these tests).
type errorsAfter struct {
	*cwRun
	after int
}

func (m *errorsAfter) GetMetricData(ctx context.Context, in *cloudwatch.GetMetricDataInput, o ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	out, err := m.cwRun.GetMetricData(ctx, in, o...)
	if err != nil || m.polls() <= m.after {
		return out, err
	}
	for i, q := range in.MetricDataQueries {
		if q.MetricStat != nil && *q.MetricStat.Metric.MetricName == "Errors" && len(out.MetricDataResults[i].Values) > 0 {
			out.MetricDataResults[i] = cwtypes.MetricDataResult{Id: q.Id, Values: []float64{300}}
		}
	}
	return out, nil
}

func strictBakeService(t *testing.T, series func(string) fnSeries, errsAfterPoll int) (*env, Input, *cwRun, Deps) {
	t.Helper()
	e, in, cw, d := firstDataService(t, allTraffic, nil, series)
	r, err := strategy.Resolve("prod", nil, strategy.Flags{}) // the default: the strict bake
	if err != nil || r.Bake != strategy.StrictDefaultBake {
		t.Fatalf("prod default: %+v %v", r, err)
	}
	in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyGradual, r.Policy()
	if errsAfterPoll > 0 {
		d.Clients.Metrics = &errorsAfter{cwRun: cw, after: errsAfterPoll}
	}
	return e, in, cw, d
}

func TestStrictBakeIsOneHoldAfterThe100(t *testing.T) {
	e, in, cw, d := strictBakeService(t, func(string) fnSeries { return fnSeries{arrive: 15 * time.Second, inv: 1000} }, 0)
	rec, ctx := telemetrytest.NewPhasesRecorder(t)
	rep, err := Deploy(ctx, d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	requireFinalCheck(t, rep, "decision=data_present")
	// 4 stages of 45 s, then ONE hold of the bake (120 s): no grace on top of it.
	if want := 4*3 + int(strategy.StrictDefaultBake/(15*time.Second)); cw.polls() != want {
		t.Fatalf("%d polls, want %d", cw.polls(), want)
	}
	bakes := 0
	for _, st := range rec.Named(telemetry.SpanStage) {
		if st.String("stage.kind") == "bake" {
			bakes++
			if v, _ := st.Attr("traffic.percent"); v.AsInt64() != 100 {
				t.Fatalf("bake at %d%%, want 100%%", v.AsInt64())
			}
		}
	}
	if bakes != 2 { // one per function
		t.Fatalf("%d bake stages, want 2", bakes)
	}
}

// No data ever: the bake is the cap (no 180 s grace after it) and the message says a bake was waited.
func TestStrictBakeWithoutDataFailsAtTheBakeCap(t *testing.T) {
	e, in, _, d := strictBakeService(t, func(string) fnSeries { return fnSeries{arrive: -1} }, 0)
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "1")
	requireFinalCheck(t, rep, "decision=no_data")
	if m := err.Error(); !strings.Contains(m, "120 s bake") {
		t.Fatalf("the rollback message does not name the bake: %v", err)
	}
	o := BuildOutcome(err, rep, "svc", "prod", outcome.Env{})
	if !strings.Contains(o.What, "had **no data after a 120 s bake**") {
		t.Fatalf("outcome what = %q, want the bake that was waited for", o.What)
	}
}

// Errors that start at the 100% roll back during the bake, and the catalog says so.
func TestStrictBakeRollsBackWhenErrorsStartAt100(t *testing.T) {
	e, in, _, d := strictBakeService(t, func(string) fnSeries { return fnSeries{arrive: 15 * time.Second, inv: 1000} }, 12)
	rep, err := Deploy(t.Context(), d, in)
	if err == nil || rep.Result != string(model.OpRolledBack) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "1")
	id, f := ClassifyOutcome(err, rep, "svc", "prod")
	if id != outcome.RolledBackErrors || !strings.Contains(f.Detail, "errors started at 100%") {
		t.Fatalf("outcome %s detail %q, want rolled_back.errors saying the errors started at 100%%", id, f.Detail)
	}
	if f.LiveVersion != "1" || f.Percent != 100 || f.Threshold <= 0 || f.ErrorRate <= f.Threshold {
		t.Fatalf("facts live %q percent %d rate %v threshold %v, want v1 live again, 100%% and the rate over the policy", f.LiveVersion, f.Percent, f.ErrorRate, f.Threshold)
	}
}
