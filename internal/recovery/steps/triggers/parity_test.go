package triggers_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// Parity with internal/deployer/events.go. The original is a method of
// *deployer.Deployer on concrete SDK clients (not callable without modifying it),
// so these cases pin the calls its code makes for the same inputs, read from
// syncEvents / syncSQSEvent / syncKinesisEvent / syncEventBridgeRule /
// syncScheduleRule / ensureLambdaPermission on the base branch. Declared
// differences (order by type, pagination, parse first) are in the package doc.
func TestParityWithSyncEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := syncInput()
	in.Events = []map[string]any{
		{"sqs": map[string]any{"arn": queue}},
		{"kinesis": map[string]any{"arn": stream}},
		{"eventBridge": map[string]any{"name": "orders", "eventBus": "bus1", "pattern": map[string]any{"source": []any{"orders"}}}},
		{"schedule": map[string]any{"name": "nightly", "rate": "rate(1 day)", "input": map[string]any{"k": "v"}}},
		{"httpApi": map[string]any{"path": "/x", "method": "GET"}}, // skipped
	}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	a := e.aws
	// SQS: default batch 10, enabled, qualified function name, no starting position.
	sqs, kin := a.created[0], a.created[1]
	if aws.ToString(sqs.EventSourceArn) != queue || aws.ToInt32(sqs.BatchSize) != 10 || !aws.ToBool(sqs.Enabled) ||
		aws.ToString(sqs.FunctionName) != fn+":live" || sqs.StartingPosition != "" {
		t.Fatalf("sqs create = %+v", sqs)
	}
	// Kinesis: default batch 100 and LATEST.
	if aws.ToString(kin.EventSourceArn) != stream || aws.ToInt32(kin.BatchSize) != 100 || kin.StartingPosition != lambdatypes.EventSourcePositionLatest || !aws.ToBool(kin.Enabled) {
		t.Fatalf("kinesis create = %+v", kin)
	}
	if len(a.puts) != 2 {
		t.Fatalf("PutRule calls = %d", len(a.puts))
	}
	// EventBridge rule: name <fn>-eb-<name>, pattern JSON, enabled, custom bus.
	eb := a.puts[0]
	if aws.ToString(eb.Name) != fn+"-eb-orders" || aws.ToString(eb.EventPattern) != `{"source":["orders"]}` || eb.State != ebtypes.RuleStateEnabled || aws.ToString(eb.EventBusName) != "bus1" || eb.ScheduleExpression != nil {
		t.Fatalf("eventbridge rule = %+v", eb)
	}
	// Schedule rule: name <fn>-schedule-<name>, expression, no pattern, no bus.
	sc := a.puts[1]
	if aws.ToString(sc.Name) != fn+"-schedule-nightly" || aws.ToString(sc.ScheduleExpression) != "rate(1 day)" || sc.EventPattern != nil || sc.EventBusName != nil {
		t.Fatalf("schedule rule = %+v", sc)
	}
	// Targets: id <rule>-target, the alias ARN, the schedule input; the bus on the EB one.
	t0, t1 := a.putTargets[0], a.putTargets[1]
	if aws.ToString(t0.Rule) != fn+"-eb-orders" || aws.ToString(t0.EventBusName) != "bus1" || len(t0.Targets) != 1 ||
		aws.ToString(t0.Targets[0].Id) != fn+"-eb-orders-target" || aws.ToString(t0.Targets[0].Arn) != aliasARN || t0.Targets[0].Input != nil {
		t.Fatalf("eb targets = %+v", t0)
	}
	if aws.ToString(t1.Targets[0].Id) != fn+"-schedule-nightly-target" || aws.ToString(t1.Targets[0].Input) != `{"k":"v"}` {
		t.Fatalf("schedule targets = %+v", t1)
	}
	// Permissions: eb-<rule>, events principal, invoke action, qualifier, rule ARN.
	if len(a.added) != 2 {
		t.Fatalf("AddPermission calls = %d", len(a.added))
	}
	p := a.added[0]
	if aws.ToString(p.StatementId) != "eb-"+fn+"-eb-orders" || aws.ToString(p.Principal) != "events.amazonaws.com" || aws.ToString(p.Action) != "lambda:InvokeFunction" ||
		aws.ToString(p.FunctionName) != fn || aws.ToString(p.Qualifier) != "live" || aws.ToString(p.SourceArn) != "arn:aws:events:us-east-1:123456789012:rule/"+fn+"-eb-orders" {
		t.Fatalf("permission = %+v", p)
	}
}

// The stale cleanup is the original's, in the original's order: targets, rule, permission.
func TestParityStaleRuleRemovalOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedRule(fn + "-eb-old")
	en := e.engine()
	s := e.steps(en)
	in := syncInput()
	if _, err := s.Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	e.validate(en, `{"healthcheck":"passed"}`)
	if _, err := s.RemoveStale(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, n := range e.log.get() {
		switch n {
		case "ListTargetsByRule", "RemoveTargets", "DeleteRule", "RemovePermission":
			seq = append(seq, n)
		}
	}
	want := []string{"ListTargetsByRule", "RemoveTargets", "DeleteRule", "RemovePermission"}
	if len(seq) < 4 || seq[len(seq)-4] != want[0] || seq[len(seq)-3] != want[1] || seq[len(seq)-2] != want[2] || seq[len(seq)-1] != want[3] {
		t.Fatalf("sequence = %v", seq)
	}
	if len(e.aws.removed) != 1 || len(e.aws.removed[0].Ids) != 1 || e.aws.removed[0].Ids[0] != fn+"-eb-old-target" {
		t.Fatalf("removed targets = %+v", e.aws.removed)
	}
}

// Update of an existing mapping, and the defaults of the optional fields, as in
// syncSQSEvent / syncKinesisEvent.
func TestParityUpdateOfExistingMappingsAndDefaults(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(queue, 1)
	e.aws.seedMapping(stream, 1)
	in := syncInput()
	in.Events = []map[string]any{
		{"sqs": map[string]any{"arn": queue, "batchSize": 20, "maximumBatchingWindow": 4, "functionResponseType": "ReportBatchItemFailures", "maximumConcurrency": 6}},
		{"kinesis": map[string]any{"arn": stream, "batchSize": 50}},
	}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if len(e.aws.created) != 0 || len(e.aws.updated) != 2 {
		t.Fatalf("created %d updated %d, want only updates", len(e.aws.created), len(e.aws.updated))
	}
	sqs, kin := e.aws.updated[0], e.aws.updated[1]
	if aws.ToString(sqs.FunctionName) != fn+":live" || aws.ToInt32(sqs.BatchSize) != 20 || aws.ToInt32(sqs.MaximumBatchingWindowInSeconds) != 4 ||
		len(sqs.FunctionResponseTypes) != 1 || sqs.FunctionResponseTypes[0] != lambdatypes.FunctionResponseTypeReportBatchItemFailures ||
		sqs.ScalingConfig == nil || aws.ToInt32(sqs.ScalingConfig.MaximumConcurrency) != 6 {
		t.Fatalf("sqs update = %+v", sqs)
	}
	// Kinesis update: batch only; no starting position, no window when not set.
	if aws.ToInt32(kin.BatchSize) != 50 || kin.MaximumBatchingWindowInSeconds != nil || kin.FunctionResponseTypes != nil || kin.ScalingConfig != nil {
		t.Fatalf("kinesis update = %+v", kin)
	}
	// Defaults on create: no ScalingConfig and no FunctionResponseTypes unless configured.
	e2 := newEnv(t)
	in2 := syncInput()
	in2.Events = []map[string]any{{"sqs": map[string]any{"arn": queue}}}
	if _, err := e2.steps(e2.engine()).Sync(t.Context(), in2); err != nil {
		t.Fatal(err)
	}
	c := e2.aws.created[0]
	if c.ScalingConfig != nil || c.FunctionResponseTypes != nil || c.MaximumBatchingWindowInSeconds != nil {
		t.Fatalf("defaults = %+v", c)
	}
}

// Per rule the original calls PutRule, then PutTargets, then AddPermission.
func TestParityRuleCallOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := syncInput()
	in.Events = events()[1:3] // schedule and eventBridge
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, n := range e.log.get() {
		switch n {
		case "PutRule", "PutTargets", "AddPermission":
			seq = append(seq, n)
		}
	}
	want := []string{"PutRule", "PutTargets", "AddPermission", "PutRule", "PutTargets", "AddPermission"}
	if len(seq) != len(want) {
		t.Fatalf("sequence = %v", seq)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("sequence = %v, want %v", seq, want)
		}
	}
}
