package model

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestKeys(t *testing.T) {
	t.Parallel()
	if got, want := PartitionKey("123", "us-east-1", "platform-test", "dev"), "SERVICE#123#us-east-1#platform-test#dev"; got != want {
		t.Fatalf("PK = %q, want %q", got, want)
	}
	if got, want := StepSK("op-X", 2), "OP#op-X#STEP#000000000002"; got != want {
		t.Fatalf("step SK = %q, want %q", got, want)
	}
	if got, want := FunctionSK("op-X", "tracehttp"), "OP#op-X#FUNCTION#tracehttp"; got != want {
		t.Fatalf("function SK = %q, want %q", got, want)
	}
	if StepSK("op-X", 9) >= StepSK("op-X", 10) {
		t.Fatal("step SKs must sort in numeric order")
	}
}

func TestStepStateMachine(t *testing.T) {
	t.Parallel()
	ok := map[[2]StepStatus]bool{
		{StepIntent, StepUnknown}:    true,
		{StepIntent, StepConfirmed}:  true,
		{StepIntent, StepFailed}:     true,
		{StepUnknown, StepConfirmed}: true,
		{StepUnknown, StepFailed}:    true,
	}
	all := []StepStatus{StepIntent, StepUnknown, StepConfirmed, StepFailed}
	for _, from := range all {
		for _, to := range all {
			if got := from.CanTransitionTo(to); got != ok[[2]StepStatus{from, to}] {
				t.Errorf("%s -> %s = %t, want %t", from, to, got, !got)
			}
		}
	}
}

func TestOpStatusFinal(t *testing.T) {
	t.Parallel()
	for _, s := range []OpStatus{OpSucceeded, OpRolledBack, OpCancelled, OpAdopted, OpFailed} {
		if !s.IsFinal() {
			t.Errorf("%s must be final", s)
		}
	}
	for _, s := range []OpStatus{OpPending, OpRunning, OpBlocked, OpRollingBack} {
		if s.IsFinal() {
			t.Errorf("%s must not be final", s)
		}
	}
}

func TestLeaseExpiresAtIsEpochMillis(t *testing.T) {
	t.Parallel()
	f, ok := reflect.TypeFor[State]().FieldByName("LeaseExpiresAt")
	if !ok || f.Type.Kind() != reflect.Int64 {
		t.Fatalf("LeaseExpiresAt must be int64 epoch milliseconds, got %v", f.Type)
	}
	if tag := f.Tag.Get("dynamodbav"); tag != "leaseExpiresAt,omitempty" {
		t.Fatalf("tag = %q", tag)
	}
}

// The store (S1) marshals rows with dynamodbav tags: pin that the contract rows
// round-trip and that omitempty drops zero values, so a zero lease expiry never
// becomes a stored "0" that a condition could read.
func TestRowsRoundTripThroughAttributeValue(t *testing.T) {
	t.Parallel()
	in := State{Generation: 12, LeaseEpoch: 4, LeaseExpiresAt: 1764100000000}
	av, err := attributevalue.MarshalMap(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out State
	if err := attributevalue.UnmarshalMap(av, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Generation != 12 || out.LeaseEpoch != 4 || out.LeaseExpiresAt != 1764100000000 {
		t.Fatalf("round trip lost data: %+v", out)
	}
	zero, err := attributevalue.MarshalMap(State{Generation: 1})
	if err != nil {
		t.Fatalf("marshal zero: %v", err)
	}
	if _, ok := zero["leaseExpiresAt"]; ok {
		t.Fatalf("zero leaseExpiresAt must be omitted, got %v", zero["leaseExpiresAt"])
	}
}

// The new contract fields are omitempty: a manifest or baseline written before
// they existed must serialize exactly as it did.
func TestNewSnapshotFieldsAreOmittedWhenEmpty(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(FunctionSnapshot{Name: "f", Exists: true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{"state", "lastUpdateStatus", "architectures", "vpcSubnetIds", "vpcSecurityGroupIds", "publishedCodeSha256", "provisionedStatus"} {
		if strings.Contains(string(b), `"`+key+`"`) {
			t.Fatalf("empty %s must be omitted, got %s", key, b)
		}
	}
}

// A row written before Revision existed must read as revision 0 and, because the
// field is omitempty, a zero revision is not stored.
func TestStepAndFunctionRevisionRoundTripAndOmit(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]any{
		"step":     Step{Revision: 3},
		"function": FunctionRow{Revision: 3},
	} {
		av, err := attributevalue.MarshalMap(row)
		if err != nil {
			t.Fatalf("%s marshal: %v", name, err)
		}
		if _, ok := av["revision"]; !ok {
			t.Fatalf("%s: revision 3 must be stored", name)
		}
	}
	zeroStep, err := attributevalue.MarshalMap(Step{})
	if err != nil {
		t.Fatalf("marshal zero step: %v", err)
	}
	if _, ok := zeroStep["revision"]; ok {
		t.Fatalf("zero revision must be omitted, got %v", zeroStep["revision"])
	}
	var back Step
	if err := attributevalue.UnmarshalMap(zeroStep, &back); err != nil || back.Revision != 0 {
		t.Fatalf("a row without revision must read as 0, got %d (%v)", back.Revision, err)
	}
}

// Reauthorization is its own audit record: the fields are omitempty (an op that
// was never reauthorized stores none of them) and they do not share attributes
// with the adopt record.
func TestOpReauthorizationFieldsAreSeparateFromAdopt(t *testing.T) {
	t.Parallel()
	zero, err := attributevalue.MarshalMap(Op{Kind: OpKindDeploy})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, k := range []string{"reauthorizedBy", "reauthorizeReason", "reauthorizedFromGeneration"} {
		if _, ok := zero[k]; ok {
			t.Fatalf("an op never reauthorized must not store %s", k)
		}
	}
	av, err := attributevalue.MarshalMap(Op{AdoptActor: "a", AdoptReason: "drift", ReauthorizedBy: "b", ReauthorizeReason: "stale", ReauthorizedFromGeneration: 12})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back Op
	if err := attributevalue.UnmarshalMap(av, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.AdoptActor != "a" || back.ReauthorizedBy != "b" || back.ReauthorizedFromGeneration != 12 {
		t.Fatalf("the two audit records must coexist: %+v", back)
	}
}

// BlockedAt, CancelActor and CancelReason are additive: a row that never had
// them stores nothing, and they round-trip when set.
func TestBlockAndCancelAuditFieldsAreOptional(t *testing.T) {
	zero, err := attributevalue.MarshalMap(Op{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, k := range []string{"blockedAt", "cancelActor", "cancelReason"} {
		if _, ok := zero[k]; ok {
			t.Fatalf("an op without %s must not store it", k)
		}
	}
	av, err := attributevalue.MarshalMap(Op{BlockedAt: 1700000000123, CancelActor: "sha256:0123456789abcdef", CancelReason: "stuck deploy"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if av["blockedAt"] == nil || av["cancelActor"] == nil || av["cancelReason"] == nil {
		t.Fatalf("attribute names: %v", av)
	}
	var back Op
	if err := attributevalue.UnmarshalMap(av, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.BlockedAt != 1700000000123 || back.CancelActor != "sha256:0123456789abcdef" || back.CancelReason != "stuck deploy" {
		t.Fatalf("round trip: %+v", back)
	}
	// An old row (without the attributes) reads with zero values.
	var old Op
	if err := attributevalue.UnmarshalMap(map[string]types.AttributeValue{"kind": &types.AttributeValueMemberS{Value: "DEPLOY"}}, &old); err != nil || old.BlockedAt != 0 || old.CancelActor != "" {
		t.Fatalf("old row: %+v %v", old, err)
	}
}

func TestOnboardGenerationIsOne(t *testing.T) {
	t.Parallel()
	if OnboardGeneration != 1 {
		t.Fatalf("OnboardGeneration = %d, want 1 (the generation the onboarding leaves)", OnboardGeneration)
	}
}

// The snapshot additions are optional: a snapshot without them marshals as
// before, and they round-trip when set.
func TestSnapshotContract9FieldsAreOptionalAndRoundTrip(t *testing.T) {
	t.Parallel()
	old, err := json.Marshal(FunctionSnapshot{Name: "f", Exists: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"versionCodeSha256", "ephemeralStorageMb", "tracing", "deadLetter", "kmsKeyArn", "fileSystemConfigs", "logging", "vpcIpv6AllowedForDualStack"} {
		if strings.Contains(string(old), k) {
			t.Fatalf("an empty snapshot must not write %s: %s", k, old)
		}
	}
	in := FunctionSnapshot{Name: "f", Exists: true,
		VersionCodeSHA256: map[string]string{"3": "abc"},
		Latest: PublishedConfig{MemoryMB: 256, EphemeralStorageMB: 1024, Tracing: "Active", DeadLetter: "arn:dlq", KMSKeyArn: "arn:kms",
			VPCIPv6AllowedForDualStack: true,
			FileSystemConfigs:          []FileSystemConfig{{ARN: "arn:efs", LocalMountPath: "/mnt/x"}},
			Logging:                    &LoggingConfig{LogFormat: "JSON", LogGroup: "/g", ApplicationLogLevel: "INFO", SystemLogLevel: "WARN"}}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var back FunctionSnapshot
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, back) {
		t.Fatalf("round trip:\n%+v\n%+v", in, back)
	}
}

// A snapshot without the contract-9 fields encodes exactly as before (the old
// bytes, so the sha256 of a re-encoded baseline does not change), and one with
// them emits every key under its documented name.
func TestSnapshotEncodingGolden(t *testing.T) {
	t.Parallel()
	const old = `{"name":"f","exists":true,"published":{"runtime":"go1.x"}}`
	b, err := json.Marshal(FunctionSnapshot{Name: "f", Exists: true, Published: PublishedConfig{Runtime: "go1.x"}})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != old {
		t.Fatalf("encoding changed:\n got %s\nwant %s", b, old)
	}
	full := FunctionSnapshot{Name: "f", Exists: true,
		Latest:            PublishedConfig{Runtime: "r"},
		VersionCodeSHA256: map[string]string{"1": "h"},
		Published: PublishedConfig{VPCIPv6AllowedForDualStack: true, EphemeralStorageMB: 512, Tracing: "Active", DeadLetter: "d", KMSKeyArn: "k",
			FileSystemConfigs: []FileSystemConfig{{ARN: "a", LocalMountPath: "/m"}},
			Logging:           &LoggingConfig{LogFormat: "JSON", LogGroup: "g", ApplicationLogLevel: "INFO", SystemLogLevel: "WARN"}}}
	b, err = json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"name":"f","exists":true,"published":{"vpcIpv6AllowedForDualStack":true,"ephemeralStorageMb":512,"tracing":"Active","deadLetter":"d","kmsKeyArn":"k","fileSystemConfigs":[{"arn":"a","localMountPath":"/m"}],"logging":{"logFormat":"JSON","logGroup":"g","applicationLogLevel":"INFO","systemLogLevel":"WARN"}},"latest":{"runtime":"r"},"versionCodeSha256":{"1":"h"}}`
	if string(b) != want {
		t.Fatalf("encoding:\n got %s\nwant %s", b, want)
	}
}

// Env values never leave memory: neither the JSON (baseline in S3) nor the
// dynamodbav encoding carries them, while EnvKeys and RevisionID do.
func TestEnvValuesAreNeverSerialized(t *testing.T) {
	t.Parallel()
	const secret = "SENTINEL-SECRET-VALUE-9f3a"
	fn := FunctionSnapshot{Name: "f", Exists: true,
		Published: PublishedConfig{Runtime: "go", Env: map[string]string{"TOKEN": secret, "A": "plain"}, EnvKeys: []string{"A", "TOKEN"}, RevisionID: "rev-1"},
		Latest:    PublishedConfig{Env: map[string]string{"X": secret}, EnvKeys: []string{"X"}, RevisionID: "rev-2"}}
	b, err := json.Marshal(fn)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), secret) || strings.Contains(string(b), "plain") || strings.Contains(string(b), `"env"`) {
		t.Fatalf("env values leaked into JSON: %s", b)
	}
	for _, want := range []string{`"envKeys":["A","TOKEN"]`, `"revisionId":"rev-1"`, `"envKeys":["X"]`, `"revisionId":"rev-2"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("missing %s in %s", want, b)
		}
	}
	// dynamodbav: a COMPLETE snapshot, walked recursively (fmt would print the
	// nested members as pointers and hide a leak).
	m, err := attributevalue.MarshalMap(fn)
	if err != nil {
		t.Fatal(err)
	}
	var leaks []string
	walkAVMap(m, "", &leaks, secret)
	if len(leaks) > 0 {
		t.Fatalf("env leaked into dynamodbav: %v", leaks)
	}
	var avBack FunctionSnapshot
	if err := attributevalue.UnmarshalMap(m, &avBack); err != nil {
		t.Fatal(err)
	}
	if avBack.Published.Env != nil || avBack.Latest.Env != nil {
		t.Fatalf("dynamodbav round trip must carry no env values: %+v", avBack)
	}
	var back FunctionSnapshot
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Published.Env != nil || back.Latest.Env != nil {
		t.Fatalf("decoded snapshot must carry no env values: %+v", back)
	}
	if !reflect.DeepEqual(back.Published.EnvKeys, []string{"A", "TOKEN"}) || back.Published.RevisionID != "rev-1" {
		t.Fatalf("keys/revision not round-tripped: %+v", back.Published)
	}
	// The in-memory value is untouched by encoding.
	if fn.Published.Env["TOKEN"] != secret {
		t.Fatal("encoding must not alter the in-memory snapshot")
	}
}

// Golden of the key names (L1, S4 and L3 reference them) and of the old encoding.
func TestEnvKeysAndRevisionGolden(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(PublishedConfig{EnvKeys: []string{"A"}, RevisionID: "r"})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"envKeys":["A"],"revisionId":"r"}` {
		t.Fatalf("key names changed: %s", b)
	}
	old, err := json.Marshal(PublishedConfig{Runtime: "go", MemoryMB: 128})
	if err != nil {
		t.Fatal(err)
	}
	if string(old) != `{"runtime":"go","memoryMb":128}` {
		t.Fatalf("old encoding changed: %s", old)
	}
}

// walkAV walks an AttributeValue tree and reports every key named env (any case)
// and every string equal to or containing the forbidden value.
func walkAV(v types.AttributeValue, path string, leaks *[]string, forbidden string) {
	switch x := v.(type) {
	case *types.AttributeValueMemberM:
		walkAVMap(x.Value, path, leaks, forbidden)
	case *types.AttributeValueMemberL:
		for i, e := range x.Value {
			walkAV(e, fmt.Sprintf("%s[%d]", path, i), leaks, forbidden)
		}
	case *types.AttributeValueMemberS:
		if strings.Contains(x.Value, forbidden) || strings.Contains(x.Value, "plain") {
			*leaks = append(*leaks, path+"="+x.Value)
		}
	case *types.AttributeValueMemberSS:
		for _, e := range x.Value {
			if strings.Contains(e, forbidden) || strings.Contains(e, "plain") {
				*leaks = append(*leaks, path+"="+e)
			}
		}
	}
}

func walkAVMap(m map[string]types.AttributeValue, path string, leaks *[]string, forbidden string) {
	for k, e := range m {
		if strings.EqualFold(k, "env") {
			*leaks = append(*leaks, path+"/"+k)
		}
		walkAV(e, path+"/"+k, leaks, forbidden)
	}
}

// BlueVersion and TrafficClass are additive: a row written before they existed
// decodes the same and reads as a new alias; set values round-trip; empty ones
// are not stored (the row keeps its shape).
func TestFunctionRowBaselineFieldsRoundTripAndOmit(t *testing.T) {
	t.Parallel()
	in := FunctionRow{Revision: 2, BlueVersion: "7", TrafficClass: TrafficWithTraffic}
	av, err := attributevalue.MarshalMap(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := av["blueVersion"].(*types.AttributeValueMemberS).Value; got != "7" {
		t.Fatalf("blueVersion = %q", got)
	}
	if got := av["trafficClass"].(*types.AttributeValueMemberS).Value; got != "with_traffic" {
		t.Fatalf("trafficClass = %q", got)
	}
	var back FunctionRow
	if err := attributevalue.UnmarshalMap(av, &back); err != nil || !reflect.DeepEqual(in, back) {
		t.Fatalf("round trip: %+v (%v)", back, err)
	}
	zero, err := attributevalue.MarshalMap(FunctionRow{Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"blueVersion", "trafficClass"} {
		if _, ok := zero[k]; ok {
			t.Fatalf("empty %s must be omitted", k)
		}
	}
	j, err := json.Marshal(FunctionRow{})
	if err != nil || strings.Contains(string(j), "blueVersion") || strings.Contains(string(j), "trafficClass") {
		t.Fatalf("json must omit empty fields: %s (%v)", j, err)
	}
	// An old row (no new attributes) decodes and reads as a new alias.
	old := map[string]types.AttributeValue{"revision": &types.AttributeValueMemberN{Value: "5"}}
	var o FunctionRow
	if err := attributevalue.UnmarshalMap(old, &o); err != nil || o.Revision != 5 {
		t.Fatalf("old row: %+v (%v)", o, err)
	}
	if b := o.AliasBaseline(); !b.NewAlias() || b.Traffic != "" {
		t.Fatalf("old row baseline = %+v", b)
	}
}

func TestFunctionRowAliasBaseline(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		row  FunctionRow
		want AliasBaseline
	}{
		"with traffic": {FunctionRow{BlueVersion: "3", TrafficClass: TrafficWithTraffic}, AliasBaseline{"3", TrafficWithTraffic}},
		"low":          {FunctionRow{BlueVersion: "3", TrafficClass: TrafficLow}, AliasBaseline{"3", TrafficLow}},
		"unknown low":  {FunctionRow{BlueVersion: "3", TrafficClass: "bogus"}, AliasBaseline{"3", TrafficLow}},
		"not recorded": {FunctionRow{BlueVersion: "3"}, AliasBaseline{"3", ""}},
		"new alias":    {FunctionRow{}, AliasBaseline{}},
	} {
		if got := tc.row.AliasBaseline(); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
	if string(TrafficLow) != "low" || string(TrafficWithTraffic) != "with_traffic" {
		t.Fatal("values must match telemetry.TrafficClass")
	}
}

// Step.Function is additive (contract-14): set values round-trip, an empty one
// is not stored, and a row written before it existed decodes with Function "".
// There is no fallback that guesses the function of such a row.
func TestStepFunctionRoundTripOmitAndOldRow(t *testing.T) {
	t.Parallel()
	in := Step{Kind: StepUpdateCode, Status: StepIntent, Desired: `{"sha":"abc"}`, Function: "api"}
	av, err := attributevalue.MarshalMap(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := av["function"].(*types.AttributeValueMemberS).Value; got != "api" {
		t.Fatalf("function = %q", got)
	}
	var back Step
	if err := attributevalue.UnmarshalMap(av, &back); err != nil || !reflect.DeepEqual(in, back) {
		t.Fatalf("round trip: %+v (%v)", back, err)
	}
	// A global step (ENSURE_IAM, RECONCILE_HTTP_API, TAKEOVER, ADOPT) has no function: nothing is stored.
	zero, err := attributevalue.MarshalMap(Step{Kind: StepEnsureIAM, Status: StepConfirmed})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := zero["function"]; ok {
		t.Fatal("an empty function must be omitted")
	}
	j, err := json.Marshal(Step{Kind: StepEnsureIAM})
	if err != nil || strings.Contains(string(j), `"function"`) {
		t.Fatalf("json must omit an empty function: %s (%v)", j, err)
	}
	// An old row (no `function` attribute) decodes the same, with Function "".
	old := map[string]types.AttributeValue{
		"kind":    &types.AttributeValueMemberS{Value: "UPDATE_CODE"},
		"status":  &types.AttributeValueMemberS{Value: "CONFIRMED"},
		"desired": &types.AttributeValueMemberS{Value: `{"sha":"abc"}`},
	}
	var o Step
	if err := attributevalue.UnmarshalMap(old, &o); err != nil || o.Function != "" || o.Kind != StepUpdateCode || o.Desired != `{"sha":"abc"}` {
		t.Fatalf("old row: %+v (%v)", o, err)
	}
}
