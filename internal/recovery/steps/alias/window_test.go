package alias_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
)

// batchCW answers GetMetricData only, paginating every call in two pages.
type batchCW struct {
	fakeCW
	queries []int
}

func (b *batchCW) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	if in.NextToken == nil {
		b.queries = append(b.queries, len(in.MetricDataQueries))
		half := len(in.MetricDataQueries) / 2
		return &cloudwatch.GetMetricDataOutput{MetricDataResults: b.answer(in.MetricDataQueries[:half]), NextToken: aws.String("p2")}, nil
	}
	return &cloudwatch.GetMetricDataOutput{MetricDataResults: b.answer(in.MetricDataQueries[len(in.MetricDataQueries)/2:])}, nil
}

func (b *batchCW) answer(qs []cwtypes.MetricDataQuery) []cwtypes.MetricDataResult {
	var out []cwtypes.MetricDataResult
	for _, q := range qs {
		v := 100.0
		if aws.ToString(q.MetricStat.Metric.MetricName) == "Errors" {
			v = 1
		}
		out = append(out, cwtypes.MetricDataResult{Id: q.Id, Values: []float64{v}})
	}
	return out
}

// One GetMetricData carries up to 250 functions (500 queries); more are split; pages are followed.
func TestReadWindowBatchesAndPaginates(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	cw := &batchCW{}
	ctl, err := alias.New(alias.Config{Engine: e.eng, Steps: e.store, PK: pk, OpID: opID, Lambda: e.lam, Invoker: e.lam, Metrics: cw, Clock: e.clock})
	if err != nil {
		t.Fatal(err)
	}
	var qs []alias.WindowQuery
	for i := range 300 {
		qs = append(qs, alias.WindowQuery{Function: fmt.Sprintf("fn%03d", i), Version: "2"})
	}
	got, err := ctl.ReadWindow(t.Context(), live, qs)
	if err != nil || len(got) != 300 {
		t.Fatalf("ReadWindow: %d %v", len(got), err)
	}
	if len(cw.queries) != 2 || cw.queries[0] != 500 || cw.queries[1] != 100 {
		t.Fatalf("queries per call = %v, want [500 100]", cw.queries)
	}
	if r := got["fn299"]; r.Errors != 1 || r.Invocations != 100 || r.Datapoints != 1 {
		t.Fatalf("fn299 = %+v", r)
	}
}
