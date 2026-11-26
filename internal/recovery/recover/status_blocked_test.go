package recover

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// putBlocked seeds a blocked service with its op.
func putBlocked(e *statusEnv, service, stage string, reason model.BlockReason, step int64) {
	pk := statusTestPK(service, stage)
	op := statusTestOp(pk, "op-"+service, model.OpBlocked)
	op.BlockReason, op.BlockedStep = reason, step
	e.put(statusTestState(pk, model.AvailabilityBlocked, "op-"+service), op)
}

func TestStatusBlockedNone(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(statusTestState(statusTestPK("orders", "prod"), model.AvailabilityAvailable, ""))
	got, err := statusReader(e).Blocked(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 0 || got.Blocked == nil || len(got.Blocked) != 0 {
		t.Fatalf("got %+v", got)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil {
		t.Fatal(err)
	}
	if want := "{\n  \"schemaVersion\": 1,\n  \"count\": 0,\n  \"blocked\": [],\n  \"unreadable\": []\n}\n"; out.String() != want {
		t.Fatalf("got %q", out.String())
	}
	out.Reset()
	if err := got.WriteText(&out); err != nil || !strings.Contains(out.String(), "No blocked services") {
		t.Fatalf("err=%v %q", err, out.String())
	}
}

func TestStatusBlockedOneGolden(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	putBlocked(e, "orders", "prod", model.BlockAWSResultUnknown, 2)
	got, err := statusReader(e).Blocked(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil {
		t.Fatal(err)
	}
	const golden = `{
  "schemaVersion": 1,
  "count": 1,
  "blocked": [
    {
      "service": "orders",
      "stage": "prod",
      "account": "111111111111",
      "region": "us-east-1",
      "operationId": "op-orders",
      "reason": "AWS_RESULT_UNKNOWN",
      "message": "an AWS call was sent but its result is unknown; what was applied has to be checked",
      "step": 2,
      "since": null,
      "suggestedCommand": "draft-deploy resume --service-name orders --stage prod"
    }
  ],
  "unreadable": []
}
`
	if out.String() != golden {
		t.Fatalf("contract with C4 changed (bump schemaVersion if intended):\n%s", out.String())
	}
}

func TestStatusBlockedManyIsSortedAndFiltered(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	// Inserted out of order on purpose; AVAILABLE, BUSY and OP/STEP rows must
	// not show up.
	putBlocked(e, "zeta", "dev", model.BlockDrift, 0)
	e.put(statusTestState(statusTestPK("busy", "dev"), model.AvailabilityBusy, "op-busy"), statusTestOp(statusTestPK("busy", "dev"), "op-busy", model.OpRunning))
	putBlocked(e, "alpha", "prod", model.BlockLeaseLost, 1)
	putBlocked(e, "alpha", "dev", model.BlockCheckFailed, 3)
	e.put(statusTestState(statusTestPK("free", "dev"), model.AvailabilityAvailable, ""))
	// An OP row that happens to carry availability-like text must not match: the
	// filter is on SK = STATE too.
	got, err := statusReader(e).Blocked(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, b := range got.Blocked {
		ids = append(ids, b.Service+"/"+b.Stage)
	}
	if want := "alpha/dev alpha/prod zeta/dev"; strings.Join(ids, " ") != want || got.Count != 3 {
		t.Fatalf("got %v", ids)
	}
	if got.Blocked[2].Reason != model.BlockDrift || got.Blocked[2].SuggestedCommand != `draft-deploy adopt --service-name zeta --stage dev --reason "<why>"` {
		t.Fatalf("zeta %+v", got.Blocked[2])
	}
	var out bytes.Buffer
	if err := got.WriteText(&out); err != nil || !strings.Contains(out.String(), "3 blocked service(s)") || !strings.Contains(out.String(), "step:    3") {
		t.Fatalf("err=%v %q", err, out.String())
	}
}

func TestStatusBlockedPaginatesThroughEmptyPages(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	// STATE rows interleaved with OP rows and available services, one item per
	// page: pages in between match nothing and still carry LastEvaluatedKey.
	e.put(statusTestState(statusTestPK("a", "dev"), model.AvailabilityAvailable, ""))
	putBlocked(e, "b", "dev", model.BlockAWSError, 1)
	e.put(statusTestState(statusTestPK("c", "dev"), model.AvailabilityBusy, ""))
	e.put(statusTestState(statusTestPK("d", "dev"), model.AvailabilityAvailable, ""))
	putBlocked(e, "e", "dev", model.BlockAWSError, 1)
	e.scan.pageSize = 1

	got, err := statusReader(e).Blocked(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 2 || got.Blocked[0].Service != "b" || got.Blocked[1].Service != "e" {
		t.Fatalf("got %+v", got)
	}
	if len(e.scan.calls) < len(e.scan.items) {
		t.Fatalf("only %d Scan calls for %d items: LastEvaluatedKey was not followed", len(e.scan.calls), len(e.scan.items))
	}
	for i, c := range e.scan.calls {
		if i > 0 && len(c.ExclusiveStartKey) == 0 {
			t.Fatalf("call %d has no ExclusiveStartKey", i)
		}
		if c.ConsistentRead == nil || !*c.ConsistentRead {
			t.Fatalf("call %d is not consistent", i)
		}
	}
}

func TestStatusBlockedFilterUsesAliasesOnly(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	putBlocked(e, "orders", "prod", model.BlockDrift, 1)
	if _, err := statusReader(e).Blocked(t.Context()); err != nil {
		t.Fatal(err)
	}
	in := e.scan.calls[0]
	if got := *in.FilterExpression; got != "#a0 = :v0 AND #a1 = :v1" {
		t.Fatalf("filter %q", got)
	}
	if in.ExpressionAttributeNames["#a0"] != "SK" || in.ExpressionAttributeNames["#a1"] != "availability" {
		t.Fatalf("names %v", in.ExpressionAttributeNames)
	}
}

func TestStatusBlockedWithoutOpRowStillListed(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(statusTestState(statusTestPK("orders", "prod"), model.AvailabilityBlocked, "vanished"))
	got, err := statusReader(e).Blocked(t.Context())
	if err != nil || got.Count != 1 || got.Blocked[0].Reason != "" || got.Blocked[0].Message == "" {
		t.Fatalf("err=%v got=%+v", err, got)
	}
}

func TestStatusSplitPKOfUnexpectedShape(t *testing.T) {
	t.Parallel()
	if a, r, s, st := statusSplitPK("weird"); a != "" || r != "" || s != "weird" || st != "" {
		t.Fatalf("%q %q %q %q", a, r, s, st)
	}
}

func TestStatusBlockedNeedsScanner(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	if _, err := NewStatusReader(e.st, nil, statusTestTable, nil).Blocked(t.Context()); err == nil {
		t.Fatal("want error without scanner")
	}
}

func TestStatusBlockedUnreadableRowDoesNotAbort(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	putBlocked(e, "alpha", "dev", model.BlockDrift, 1)
	// A BLOCKED STATE whose generation is not a number: it cannot be decoded.
	badPK := statusTestPK("broken", "dev")
	e.scan.items = append(e.scan.items, map[string]types.AttributeValue{
		"PK": &types.AttributeValueMemberS{Value: badPK}, "SK": &types.AttributeValueMemberS{Value: model.SKState},
		"availability": &types.AttributeValueMemberS{Value: string(model.AvailabilityBlocked)},
		"generation":   &types.AttributeValueMemberS{Value: "not-a-number"},
	})
	putBlocked(e, "zeta", "dev", model.BlockDrift, 1)

	got, err := statusReader(e).Blocked(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 2 || got.Blocked[0].Service != "alpha" || got.Blocked[1].Service != "zeta" {
		t.Fatalf("got %+v", got)
	}
	if len(got.Unreadable) != 1 || got.Unreadable[0].PK != badPK || got.Unreadable[0].Error == "" {
		t.Fatalf("unreadable %+v", got.Unreadable)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil || !strings.Contains(out.String(), `"unreadable": [`) || !strings.Contains(out.String(), badPK) {
		t.Fatalf("err=%v %s", err, out.String())
	}
	out.Reset()
	if err := got.WriteText(&out); err != nil || !strings.Contains(out.String(), "WARNING: 1 blocked row(s) could not be read") {
		t.Fatalf("err=%v %s", err, out.String())
	}
}

// failGetFor fails GetItem for one partition.
type failGetFor struct {
	awsapi.DynamoDB
	pk string
}

func (f failGetFor) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if v, ok := in.Key["PK"].(*types.AttributeValueMemberS); ok && v.Value == f.pk {
		return nil, errors.New("ProvisionedThroughputExceededException")
	}
	return f.DynamoDB.GetItem(ctx, in, o...)
}

func TestStatusBlockedFailedOpReadIsReportedAndOthersListed(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	putBlocked(e, "alpha", "dev", model.BlockDrift, 1)
	putBlocked(e, "beta", "dev", model.BlockDrift, 1)
	r := NewStatusReader(newStatusStoreOver(t, failGetFor{DynamoDB: e.ddb, pk: statusTestPK("alpha", "dev")}), e.scan, statusTestTable, statusTestClock)

	got, err := r.Blocked(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 1 || got.Blocked[0].Service != "beta" || len(got.Unreadable) != 1 || got.Unreadable[0].PK != statusTestPK("alpha", "dev") {
		t.Fatalf("got %+v", got)
	}
	if !strings.Contains(got.Unreadable[0].Error, "Throughput") {
		t.Fatalf("error %q", got.Unreadable[0].Error)
	}
}

func TestRunStatusBlockedExitsNonZeroWithUnreadable(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	putBlocked(e, "beta", "dev", model.BlockDrift, 1)
	e.scan.items = append(e.scan.items, map[string]types.AttributeValue{
		"PK": &types.AttributeValueMemberS{Value: statusTestPK("broken", "dev")}, "SK": &types.AttributeValueMemberS{Value: model.SKState},
		"availability": &types.AttributeValueMemberS{Value: string(model.AvailabilityBlocked)},
		"generation":   &types.AttributeValueMemberS{Value: "x"},
	})
	var out bytes.Buffer
	env, _ := runEnv(e, true, &out)
	err := RunStatus(t.Context(), env, StatusOptions{Blocked: true, JSON: true})
	if !errors.Is(err, ErrBlockedUnreadable) {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(out.String(), `"service": "beta"`) {
		t.Fatalf("the readable rows must still be printed: %s", out.String())
	}
}

func TestStatusBlockedCarriesTraceID(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	op := statusTestOp(pk, "op-orders", model.OpBlocked)
	op.BlockReason = model.BlockDrift
	op.TraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	e.put(statusTestState(pk, model.AvailabilityBlocked, "op-orders"), op)
	putBlocked(e, "plain", "dev", model.BlockDrift, 1)
	got, err := statusReader(e).Blocked(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.Blocked[0].TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || got.Blocked[1].TraceID != "" {
		t.Fatalf("got %+v", got.Blocked)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil || strings.Count(out.String(), "traceId") != 1 {
		t.Fatalf("traceId must appear only where known: %s", out.String())
	}
}
