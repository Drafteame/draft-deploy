package recover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
)

func statusReq(service, stage string) StatusRequest {
	return StatusRequest{Account: "111111111111", Region: "us-east-1", Service: service, Stage: stage}
}

func statusReader(e *statusEnv) *StatusReader {
	return NewStatusReader(e.st, e.scan, statusTestTable, statusTestClock)
}

func TestStatusAvailableService(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(statusTestState(statusTestPK("orders", "prod"), model.AvailabilityAvailable, ""))

	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Registered || got.Availability != model.AvailabilityAvailable || got.Generation != 7 {
		t.Fatalf("got %+v", got)
	}
	if got.Lease != nil || got.Operation != nil || got.Block != nil {
		t.Fatalf("an available service has no lease, op or block: %+v", got)
	}
	var out bytes.Buffer
	if err := got.WriteText(&out, statusTestNow); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Availability: AVAILABLE", "Generation:   7", "Reservation:  none", "Operation:    none"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text lacks %q:\n%s", want, out.String())
		}
	}
}

func TestStatusUnregisteredService(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	got, err := statusReader(e).Service(t.Context(), statusReq("ghost", "dev"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Registered || got.SchemaVersion != StatusSchemaVersion {
		t.Fatalf("got %+v", got)
	}
	var out bytes.Buffer
	if err := got.WriteText(&out, statusTestNow); err != nil || !strings.Contains(out.String(), "not registered") {
		t.Fatalf("err=%v text=%s", err, out.String())
	}
}

func TestStatusBusyService(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, model.AvailabilityBusy, "op1")
	st.LeaseOwner, st.LeaseEpoch, st.LeaseRunID = "run-9", 3, "9001/2"
	st.LeaseExpiresAt = statusTestNow.UnixMilli() + 120_000
	e.put(st, statusTestOp(pk, "op1", model.OpRunning),
		statusTestStep(pk, "op1", 1, model.StepPreflight, model.StepConfirmed),
		statusTestStep(pk, "op1", 2, model.StepUpdateCode, model.StepIntent))

	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Lease == nil || got.Lease.Expired || got.Lease.RunID != "9001/2" || got.Lease.Owner != "run-9" {
		t.Fatalf("lease %+v", got.Lease)
	}
	if got.Operation == nil || got.Operation.Status != model.OpRunning || got.Operation.Direction != model.DirectionForward || got.Operation.Phase != model.PhaseUpdatingCode {
		t.Fatalf("op %+v", got.Operation)
	}
	if got.Block != nil || len(got.Steps) != 2 || got.Steps[1].Number != 2 || got.Steps[1].Status != model.StepIntent {
		t.Fatalf("block/steps %+v %+v", got.Block, got.Steps)
	}
	var out bytes.Buffer
	if err := got.WriteText(&out, statusTestNow); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"run 9001/2", "owner run-9", "expires at", "in 2m0s", "op1 DEPLOY, RUNNING, direction FORWARD, phase UPDATING_CODE", "step 2  UPDATE_CODE  INTENT"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text lacks %q:\n%s", want, out.String())
		}
	}
}

func TestStatusExpiredLease(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, model.AvailabilityBusy, "op1")
	st.LeaseOwner, st.LeaseEpoch, st.LeaseRunID = "run-9", 3, "9001/1"
	st.LeaseExpiresAt = statusTestNow.UnixMilli() - 1
	e.put(st, statusTestOp(pk, "op1", model.OpRunning))

	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Lease == nil || !got.Lease.Expired {
		t.Fatalf("lease %+v", got.Lease)
	}
	var out bytes.Buffer
	if err := got.WriteText(&out, statusTestNow); err != nil || !strings.Contains(out.String(), "expired at") {
		t.Fatalf("err=%v text=%s", err, out.String())
	}
}

// allBlockReasons lists the enum of K0. The test below fails if one of them has
// no row in the reason table, so a new reason cannot be forgotten.
var allBlockReasons = []model.BlockReason{
	model.BlockDrift, model.BlockUnsupportedChange, model.BlockAWSResultUnknown, model.BlockAWSError,
	model.BlockCheckFailed, model.BlockLeaseLost, model.BlockArtifactUnavailable, model.BlockIncompatibleExecutor,
	model.BlockCodeStorageQuota, model.BlockManualIntervention,
}

func TestStatusBlockedServiceEveryReason(t *testing.T) {
	t.Parallel()
	for _, reason := range allBlockReasons {
		t.Run(string(reason), func(t *testing.T) {
			t.Parallel()
			if _, ok := statusReasons[reason]; !ok {
				t.Fatalf("no entry in the reason table for %s", reason)
			}
			e := newStatusEnv(t)
			pk := statusTestPK("orders", "prod")
			op := statusTestOp(pk, "op1", model.OpBlocked)
			op.BlockReason, op.BlockedStep = reason, 2
			e.put(statusTestState(pk, model.AvailabilityBlocked, "op1"), op,
				statusTestStep(pk, "op1", 1, model.StepPreflight, model.StepConfirmed),
				statusTestStep(pk, "op1", 2, model.StepUpdateCode, model.StepUnknown))

			got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
			if err != nil {
				t.Fatal(err)
			}
			b := got.Block
			if b == nil || b.Reason != reason || b.BlockedStep != 2 {
				t.Fatalf("block %+v", b)
			}
			if b.Message == "" || strings.Contains(b.Message, "does not know") {
				t.Errorf("message %q", b.Message)
			}
			want := "draft-deploy " + statusReasons[reason].Verb + " --service-name orders --stage prod"
			if !strings.HasPrefix(b.SuggestedCommand, want) {
				t.Errorf("command %q, want prefix %q", b.SuggestedCommand, want)
			}
			if b.Step == nil || b.Step.Kind != model.StepUpdateCode || b.Step.Status != model.StepUnknown {
				t.Errorf("step %+v", b.Step)
			}
			var out bytes.Buffer
			if err := got.WriteText(&out, statusTestNow); err != nil {
				t.Fatal(err)
			}
			for _, w := range []string{b.Message, "At step:      2 UPDATE_CODE (UNKNOWN)", "Next:         " + b.SuggestedCommand} {
				if !strings.Contains(out.String(), w) {
					t.Errorf("text lacks %q:\n%s", w, out.String())
				}
			}
		})
	}
}

func TestStatusUnknownBlockReasonGetsGenericText(t *testing.T) {
	t.Parallel()
	if got := statusReasonText("BRAND_NEW"); !strings.Contains(got, "BRAND_NEW") {
		t.Fatalf("got %q", got)
	}
	if got := statusSuggestedCommand("BRAND_NEW", "a", "b"); got != "draft-deploy status --service-name a --stage b" {
		t.Fatalf("got %q", got)
	}
	if got := statusReasonText(""); !strings.Contains(got, "no reason") {
		t.Fatalf("got %q", got)
	}
}

func TestStatusJSONGolden(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, model.AvailabilityBlocked, "op1")
	op := statusTestOp(pk, "op1", model.OpBlocked)
	op.BlockReason, op.BlockedStep = model.BlockAWSResultUnknown, 2
	e.put(st, op,
		statusTestStep(pk, "op1", 1, model.StepPreflight, model.StepConfirmed),
		statusTestStep(pk, "op1", 2, model.StepUpdateCode, model.StepUnknown))

	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil {
		t.Fatal(err)
	}
	const golden = `{
  "schemaVersion": 1,
  "service": "orders",
  "stage": "prod",
  "account": "111111111111",
  "region": "us-east-1",
  "registered": true,
  "availability": "BLOCKED",
  "generation": 7,
  "lease": null,
  "operation": {
    "id": "op1",
    "kind": "DEPLOY",
    "status": "BLOCKED",
    "phase": "UPDATING_CODE",
    "direction": "FORWARD",
    "baseGeneration": 7,
    "packageRef": "s3://pkg/op1/manifest.json"
  },
  "block": {
    "reason": "AWS_RESULT_UNKNOWN",
    "message": "an AWS call was sent but its result is unknown; what was applied has to be checked",
    "blockedStep": 2,
    "step": {
      "number": 2,
      "kind": "UPDATE_CODE",
      "status": "UNKNOWN"
    },
    "suggestedCommand": "draft-deploy resume --service-name orders --stage prod"
  },
  "live": null,
  "steps": [
    {
      "number": 1,
      "kind": "PREFLIGHT",
      "status": "CONFIRMED"
    },
    {
      "number": 2,
      "kind": "UPDATE_CODE",
      "status": "UNKNOWN"
    }
  ]
}
`
	if out.String() != golden {
		t.Fatalf("JSON changed (bump schemaVersion if this is intended):\n%s", out.String())
	}
}

// statusNoWriteDDB fails the test on any write: status never writes.
type statusNoWriteDDB struct {
	awsapi.DynamoDB
	t *testing.T
}

func (d statusNoWriteDDB) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	d.t.Error("status wrote with PutItem")
	return nil, errors.New("write")
}

func (d statusNoWriteDDB) UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	d.t.Error("status wrote with UpdateItem")
	return nil, errors.New("write")
}

func (d statusNoWriteDDB) DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	d.t.Error("status wrote with DeleteItem")
	return nil, errors.New("write")
}

func (d statusNoWriteDDB) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	d.t.Error("status wrote with TransactWriteItems")
	return nil, errors.New("write")
}

func TestStatusNeverWritesAndReadsConsistently(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	op := statusTestOp(pk, "op1", model.OpBlocked)
	op.BlockReason = model.BlockDrift
	e.put(statusTestState(pk, model.AvailabilityBlocked, "op1"), op)

	rec := &statusReadRecorder{DynamoDB: statusNoWriteDDB{DynamoDB: e.ddb, t: t}}
	st := newStatusStoreOver(t, rec)
	r := NewStatusReader(st, e.scan, statusTestTable, statusTestClock)
	if _, err := r.Service(t.Context(), statusReq("orders", "prod")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Blocked(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rec.reads == 0 || rec.inconsistent != 0 {
		t.Fatalf("reads=%d inconsistent=%d", rec.reads, rec.inconsistent)
	}
	for _, c := range e.scan.calls {
		if c.ConsistentRead == nil || !*c.ConsistentRead {
			t.Fatal("Scan without ConsistentRead")
		}
	}
}

func TestStatusServiceReportsBlockedOpWithoutOpRow(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	e.put(statusTestState(statusTestPK("orders", "prod"), model.AvailabilityBlocked, "gone"))
	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Block == nil || got.Block.Reason != "" || len(got.Warnings) != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestStatusJSONIsValidJSON(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if err := (ServiceStatus{SchemaVersion: StatusSchemaVersion, Steps: []StatusStep{}}).WriteJSON(&out); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil || m["schemaVersion"] != float64(1) {
		t.Fatalf("err=%v m=%v", err, m)
	}
}

func TestStatusShowsTraceIDOfTheFirstRun(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	op := statusTestOp(pk, "op1", model.OpRunning)
	op.TraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	e.put(statusTestState(pk, model.AvailabilityBusy, "op1"), op)

	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	const want = "4bf92f3577b34da6a3ce929d0e0e4736"
	if got.Operation == nil || got.Operation.TraceID != want {
		t.Fatalf("op %+v", got.Operation)
	}
	var out bytes.Buffer
	if err := got.WriteText(&out, statusTestNow); err != nil || !strings.Contains(out.String(), "Trace:        "+want) {
		t.Fatalf("err=%v %s", err, out.String())
	}
	out.Reset()
	if err := got.WriteJSON(&out); err != nil || !strings.Contains(out.String(), `"traceId": "`+want+`"`) {
		t.Fatalf("err=%v %s", err, out.String())
	}
	// Without a traceparent (or a malformed one) the field is absent.
	op2 := statusTestOp(statusTestPK("b", "dev"), "op2", model.OpBlocked)
	op2.TraceParent = "garbage"
	if got := statusTraceID(op2.TraceParent); got != "" {
		t.Fatalf("got %q", got)
	}
}

// Rule: the release SHA of the operation (Op.ReleaseSHA) is shown next to the
// package reference in text and JSON; when empty (older OPs) nothing is printed.
func TestStatusShowsReleaseSHAOnlyWhenSet(t *testing.T) {
	t.Parallel()
	render := func(sha string) (text, js string) {
		e := newStatusEnv(t)
		pk := statusTestPK("orders", "prod")
		op := statusTestOp(pk, "op1", model.OpRunning)
		op.ReleaseSHA = sha
		e.put(statusTestState(pk, model.AvailabilityBusy, "op1"), op)
		got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
		if err != nil {
			t.Fatal(err)
		}
		var tb, jb bytes.Buffer
		if err := got.WriteText(&tb, statusTestNow); err != nil {
			t.Fatal(err)
		}
		if err := got.WriteJSON(&jb); err != nil {
			t.Fatal(err)
		}
		return tb.String(), jb.String()
	}
	const sha = "0123456789abcdef0123456789abcdef01234567"
	text, js := render(sha)
	if !strings.Contains(text, "Release SHA:  "+sha+"\n") {
		t.Errorf("text lacks the release SHA:\n%s", text)
	}
	if !strings.Contains(js, `"releaseSha": "`+sha+`"`) || !strings.Contains(js, `"schemaVersion": 1`) {
		t.Errorf("JSON lacks releaseSha or changed the schema version:\n%s", js)
	}
	text, js = render("")
	if strings.Contains(text, "Release SHA") || strings.Contains(js, "releaseSha") {
		t.Errorf("an empty release SHA must print nothing:\n%s\n%s", text, js)
	}
}

func TestStatusFunctionsShowsEveryLaneIndependently(t *testing.T) {
	t.Parallel()
	mv := func(n int64, fn string, st model.StepStatus, pct int) StatusStep {
		return StatusStep{Number: n, Kind: model.StepUpdateAlias, Status: st, Function: fn, Desired: `{"greenPercent":` + strconv.Itoa(pct) + `}`}
	}
	steps := []StatusStep{
		{Number: 1, Kind: model.StepPublishVersion, Status: model.StepConfirmed, Function: "a"},
		{Number: 2, Kind: model.StepPublishVersion, Status: model.StepIntent, Function: "b"},
		{Number: 3, Kind: model.StepPreflight, Status: model.StepConfirmed, Function: "a"},
		{Number: 4, Kind: model.StepEnsureIAM, Status: model.StepConfirmed}, // global: not a lane
		mv(5, "a", model.StepIntent, 10),
		{Number: 6, Kind: model.StepPublishVersion, Status: model.StepConfirmed, Function: "c"},
		{Number: 7, Kind: model.StepPreflight, Status: model.StepConfirmed, Function: "c"},
		mv(8, "d", model.StepConfirmed, 100),
		{Number: 9, Kind: model.StepValidateService, Status: model.StepConfirmed, Function: "d"},
	}
	got := statusFunctionsOf(steps)
	want := []StatusFunction{
		{Function: "a", State: "MOVED", LastStep: 5, Open: 5},
		{Function: "b", State: "BUILDING", LastStep: 2, Open: 2},
		{Function: "c", State: "BUILT", LastStep: 7},
		{Function: "d", State: "SERVICE_VALIDATED", LastStep: 9},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("functions = %+v, want %+v", got, want)
	}
	var out bytes.Buffer
	if err := (ServiceStatus{Registered: true, Functions: got}).WriteText(&out, statusTestNow); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "function a  MOVED  (step 5 open)") || !strings.Contains(out.String(), "function c  BUILT\n") {
		t.Fatalf("text:\n%s", out.String())
	}
	if len(statusFunctionsOf([]StatusStep{{Number: 1, Kind: model.StepEnsureIAM, Status: model.StepConfirmed}})) != 0 {
		t.Fatal("a ledger with only global steps has no per-function state")
	}
}

// A service whose run released the reservation after a clean interrupt (BUSY, open operation, no lease) says
// to run resume or rollback now.
func TestStatusTextOfAReleasedReservationNamesResumeAndRollback(t *testing.T) {
	var out strings.Builder
	st := ServiceStatus{Registered: true, Service: "api", Stage: "dev", Availability: model.AvailabilityBusy,
		Operation: &StatusOperation{ID: "op-1", Status: model.OpRunning}}
	if err := st.WriteText(&out, statusTestNow); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"Reservation:  none", "Next:         draft-deploy resume --service-name api --stage dev, or draft-deploy rollback --service-name api --stage dev"} {
		if !strings.Contains(got, want) {
			t.Fatalf("status text lacks %q:\n%s", want, got)
		}
	}
	out.Reset()
	st.Operation.Status = model.OpSucceeded
	if err := st.WriteText(&out, statusTestNow); err != nil || strings.Contains(out.String(), "Next:") {
		t.Fatalf("a closed operation got a Next line: %v\n%s", err, out.String())
	}
}

// The Next line of status and the action of the interrupted outcome name the same two commands.
func TestStatusNextLineMatchesTheInterruptedAction(t *testing.T) {
	var out strings.Builder
	st := ServiceStatus{Registered: true, Service: "api", Stage: "dev", Availability: model.AvailabilityBusy,
		Operation: &StatusOperation{ID: "op-1", Status: model.OpRunning, Direction: model.DirectionForward}}
	if err := st.WriteText(&out, statusTestNow); err != nil {
		t.Fatal(err)
	}
	action := outcome.Build(outcome.Interrupted, outcome.Facts{Service: "api", Stage: "dev"}, 4, nil, nil, outcome.Env{}).Action
	for _, cmd := range []string{"draft-deploy resume --service-name api --stage dev", "draft-deploy rollback --service-name api --stage dev"} {
		if !strings.Contains(out.String(), cmd) || !strings.Contains(action, "`"+cmd+"`") {
			t.Errorf("%q must be in the status text and in the action:\n%s\n%s", cmd, out.String(), action)
		}
	}
}

// An operation BLOCKED by a stop from outside (MANUAL_INTERVENTION) with every step closed has nothing to adopt: status says resume or
// rollback, the commands of the interrupted outcome. Drift still says adopt, and a step half done keeps the table.
func TestStatusBlockedWithNothingHalfDoneSuggestsResumeOrRollback(t *testing.T) {
	t.Parallel()
	resume, rollback := "draft-deploy resume --service-name orders --stage dev", "draft-deploy rollback --service-name orders --stage dev"
	for _, tc := range []struct {
		name   string
		reason model.BlockReason
		last   model.StepStatus
		want   string // prefix of the suggested command
		alt    string
	}{
		{"stopped from outside, all steps confirmed", model.BlockManualIntervention, model.StepConfirmed, resume, rollback},
		{"drift, all steps confirmed", model.BlockDrift, model.StepConfirmed, "draft-deploy adopt --service-name orders --stage dev", ""},
		{"stopped from outside, a step UNKNOWN", model.BlockManualIntervention, model.StepUnknown, "draft-deploy adopt --service-name orders --stage dev", ""},
		{"stopped from outside, a step INTENT", model.BlockManualIntervention, model.StepIntent, "draft-deploy adopt --service-name orders --stage dev", ""},
		{"lease lost keeps its command", model.BlockLeaseLost, model.StepConfirmed, "draft-deploy takeover --service-name orders --stage dev", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newStatusEnv(t)
			pk := statusTestPK("orders", "dev")
			op := statusTestOp(pk, "op1", model.OpBlocked)
			op.BlockReason, op.BlockedStep = tc.reason, 5
			st := statusTestState(pk, model.AvailabilityBlocked, "op1")
			st.LeaseOwner, st.LeaseEpoch, st.LeaseRunID, st.LeaseExpiresAt = "run-9", 3, "9001/1", statusTestNow.UnixMilli()+120_000
			e.put(st, op,
				statusTestStep(pk, "op1", 4, model.StepPreflight, model.StepConfirmed),
				statusTestStep(pk, "op1", 5, model.StepUpdateAlias, tc.last))
			got, err := statusReader(e).Service(t.Context(), statusReq("orders", "dev"))
			if err != nil {
				t.Fatal(err)
			}
			b := got.Block
			if b == nil || !strings.HasPrefix(b.SuggestedCommand, tc.want) || b.AlternativeCommand != tc.alt {
				t.Fatalf("block %+v, want %q and %q", b, tc.want, tc.alt)
			}
			var out bytes.Buffer
			if err := got.WriteText(&out, statusTestNow); err != nil {
				t.Fatal(err)
			}
			next := "Next:         " + b.SuggestedCommand
			if tc.alt != "" {
				next += ", or " + tc.alt
				action := outcome.Build(outcome.Interrupted, outcome.Facts{Service: "orders", Stage: "dev"}, 4, nil, nil, outcome.Env{}).Action
				if !strings.Contains(action, "`"+resume+"`") || !strings.Contains(action, "`"+rollback+"`") {
					t.Errorf("the interrupted action %q does not name the commands of status", action)
				}
			}
			if !strings.Contains(out.String(), next) || (tc.alt == "" && strings.Contains(out.String(), ", or draft-deploy")) {
				t.Errorf("text lacks %q:\n%s", next, out.String())
			}
		})
	}
}

// The ledger a failed deploy leaves after its own restore (step 6 failed, the alias went back, the validation passed) is refused by
// `resume` before anything runs: status names rollback, not resume.
func TestStatusBlockedByAFailedStepBehindAValidationSuggestsRollback(t *testing.T) {
	t.Parallel()
	rollback := "draft-deploy rollback --service-name addresses --stage dev"
	for _, tc := range []struct {
		name  string
		steps []model.StepKind
		later model.StepKind // a CONFIRMED row of the failed step's kind after it
		want  string
	}{
		{"failed step, restore and validation", []model.StepKind{model.StepReconcileHTTPAPI, model.StepUpdateAlias, model.StepValidateService}, "", rollback},
		{"the failed step ran again", []model.StepKind{model.StepReconcileHTTPAPI, model.StepUpdateAlias, model.StepValidateService}, model.StepReconcileHTTPAPI, "draft-deploy resume --service-name addresses --stage dev"},
		{"no validation in the ledger", []model.StepKind{model.StepReconcileHTTPAPI, model.StepUpdateAlias}, "", "draft-deploy resume --service-name addresses --stage dev"},
		{"a failed validation is run again by resume", []model.StepKind{model.StepValidateService}, "", "draft-deploy resume --service-name addresses --stage dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newStatusEnv(t)
			pk := statusTestPK("addresses", "dev")
			op := statusTestOp(pk, "op1", model.OpBlocked)
			op.BlockReason, op.BlockedStep = model.BlockAWSError, 6
			st := statusTestState(pk, model.AvailabilityBlocked, "op1")
			st.LeaseOwner, st.LeaseEpoch, st.LeaseRunID, st.LeaseExpiresAt = "run-9", 3, "9001/1", statusTestNow.UnixMilli()+120_000
			rows := []model.Step{statusTestStep(pk, "op1", 5, model.StepUpdateAlias, model.StepConfirmed)}
			for i, k := range tc.steps {
				status := model.StepConfirmed
				if i == 0 && k == model.StepReconcileHTTPAPI || len(tc.steps) == 1 {
					status = model.StepFailed
				}
				rows = append(rows, statusTestStep(pk, "op1", int64(6+i), k, status))
			}
			if tc.later != "" {
				rows = append(rows, statusTestStep(pk, "op1", 20, tc.later, model.StepConfirmed))
			}
			e.put(append([]any{st, op}, anySlice(rows)...)...)
			got, err := statusReader(e).Service(t.Context(), statusReq("addresses", "dev"))
			if err != nil {
				t.Fatal(err)
			}
			if b := got.Block; b == nil || b.SuggestedCommand != tc.want || b.AlternativeCommand != "" {
				t.Fatalf("block %+v, want %q", b, tc.want)
			}
			var out bytes.Buffer
			if err := got.WriteText(&out, statusTestNow); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "Next:         "+tc.want) {
				t.Errorf("text lacks the command %q:\n%s", tc.want, out.String())
			}
			if tc.want == rollback && !strings.Contains(out.String(), "resume would refuse this operation") {
				t.Errorf("text does not say why:\n%s", out.String())
			}
		})
	}
}

func anySlice(rows []model.Step) []any {
	out := make([]any, len(rows))
	for i, r := range rows {
		out[i] = r
	}
	return out
}
