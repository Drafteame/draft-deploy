package deployer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

type aliasRetryFake struct {
	updates int
	reads   int
	update  func(int) (*lambda.UpdateAliasOutput, error)
	read    func(int) (*lambda.GetAliasOutput, error)
}

func (f *aliasRetryFake) UpdateAlias(_ context.Context, _ *lambda.UpdateAliasInput, _ ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	f.updates++
	return f.update(f.updates)
}

func (f *aliasRetryFake) GetAlias(_ context.Context, _ *lambda.GetAliasInput, _ ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	f.reads++
	return f.read(f.reads)
}

func TestUpdateAliasWithRetryAcceptsSuccessfulRetryAfterThrottle(t *testing.T) {
	fake := &aliasRetryFake{
		update: func(attempt int) (*lambda.UpdateAliasOutput, error) {
			if attempt == 1 {
				return nil, &types.TooManyRequestsException{}
			}
			return &lambda.UpdateAliasOutput{AliasArn: aws.String("alias"), RevisionId: aws.String("new")}, nil
		},
		read: func(int) (*lambda.GetAliasOutput, error) {
			return &lambda.GetAliasOutput{FunctionVersion: aws.String("1"), RevisionId: aws.String("old")}, nil
		},
	}

	state, err := updateAliasWithRetry(context.Background(), fake, aliasInput("2", "old"), "2", "1", 100, func(context.Context, int) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if state.Version != "2" || fake.updates != 2 || fake.reads != 1 {
		t.Fatalf("state=%+v updates=%d reads=%d", state, fake.updates, fake.reads)
	}
}

func TestUpdateAliasWithRetryStopsAfterThrottledRecovery(t *testing.T) {
	fake := &aliasRetryFake{
		update: func(int) (*lambda.UpdateAliasOutput, error) { return nil, &types.TooManyRequestsException{} },
		read: func(int) (*lambda.GetAliasOutput, error) {
			return &lambda.GetAliasOutput{FunctionVersion: aws.String("1"), RevisionId: aws.String("old"), RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"1": 0.5}}}, nil
		},
	}

	_, err := updateAliasWithRetry(context.Background(), fake, aliasInput("2", "old"), "2", "1", 100, func(context.Context, int) error { return nil })
	if err == nil || fake.updates != aliasUpdateMaxAttempts {
		t.Fatalf("err=%v updates=%d, want throttling after %d attempts", err, fake.updates, aliasUpdateMaxAttempts)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatal("unexpected cancellation")
	}
}

func aliasInput(version, revision string) *lambda.UpdateAliasInput {
	return &lambda.UpdateAliasInput{FunctionName: aws.String("fn"), Name: aws.String("live"), FunctionVersion: aws.String(version), RevisionId: aws.String(revision), RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{}}}
}

func TestRolloutFailed(t *testing.T) {
	cfg := DefaultRolloutConfig()
	if !rolloutFailed(versionMetrics{Errors: 1, Invocations: 10, InvocationDatapoints: 1}, cfg, true) {
		t.Fatal("expected any error below minimum sample to fail")
	}
	if rolloutFailed(versionMetrics{Errors: 0, Invocations: 49, InvocationDatapoints: 1}, cfg, true) {
		t.Fatal("expected zero errors below minimum sample to pass")
	}
	if rolloutFailed(versionMetrics{Errors: 3, Invocations: 500, InvocationDatapoints: 1}, cfg, false) {
		t.Fatal("expected 0.6% error rate to pass")
	}
	if !rolloutFailed(versionMetrics{Errors: 4, Invocations: 500, InvocationDatapoints: 1}, cfg, false) {
		t.Fatal("expected 0.8% error rate to fail")
	}
}

func TestBuildHealthPayload(t *testing.T) {
	sqs := []map[string]any{{"sqs": map[string]any{}}}
	http := []map[string]any{{"http": map[string]any{}}}
	httpAPI := []map[string]any{{"httpApi": map[string]any{}}}
	schedule := []map[string]any{{"schedule": map[string]any{}}}

	tests := []struct {
		name          string
		events        []map[string]any
		engineHandler bool
		want          string
	}{
		{name: "decorators SQS handler", events: sqs, want: `{}`},
		{name: "decorators REST API handler", events: http, want: `{}`},
		{name: "decorators HTTP API handler", events: httpAPI, want: `{}`},
		{name: "decorators without events", want: `{}`},
		{name: "engine SQS handler", events: sqs, engineHandler: true, want: `{}`},
		{name: "engine plain handler", events: schedule, engineHandler: true, want: `{}`},
		{name: "engine REST API handler", events: http, engineHandler: true, want: engineHTTPHealthV1},
		{name: "engine HTTP API handler", events: httpAPI, engineHandler: true, want: engineHTTPHealthV2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(BuildHealthPayload(tt.events, tt.engineHandler)); got != tt.want {
				t.Fatalf("BuildHealthPayload() = %s, want %s", got, tt.want)
			}
		})
	}
}

// The framev2 HTTP adapter builds the request from path and httpMethod (v1)
// or rawPath and requestContext.http.method (v2).
func TestEngineHTTPHealthPayloadsTargetHealthRoute(t *testing.T) {
	var v1 struct {
		Path       string `json:"path"`
		HTTPMethod string `json:"httpMethod"`
	}
	if err := json.Unmarshal([]byte(engineHTTPHealthV1), &v1); err != nil || v1.Path != "/.health" || v1.HTTPMethod != "GET" {
		t.Fatalf("v1 payload = %+v, err=%v, want GET /.health", v1, err)
	}

	var v2 struct {
		RawPath        string `json:"rawPath"`
		RequestContext struct {
			HTTP struct {
				Method string `json:"method"`
			} `json:"http"`
		} `json:"requestContext"`
	}
	if err := json.Unmarshal([]byte(engineHTTPHealthV2), &v2); err != nil || v2.RawPath != "/.health" || v2.RequestContext.HTTP.Method != "GET" {
		t.Fatalf("v2 payload = %+v, err=%v, want GET /.health", v2, err)
	}
}

func TestHealthInvokeInputFlagsClientContext(t *testing.T) {
	payload := []byte(emptyHealthPayload)

	in := healthInvokeInput("orders-dev-consume", "7", payload)

	if aws.ToString(in.FunctionName) != "orders-dev-consume" || aws.ToString(in.Qualifier) != "7" || string(in.Payload) != string(payload) {
		t.Fatalf("invoke input = %+v, want function, qualifier and payload unchanged", in)
	}
	if in.InvocationType != types.InvocationTypeRequestResponse {
		t.Fatalf("invocation type = %s, want RequestResponse so Lambda forwards ClientContext", in.InvocationType)
	}
	decoded, err := base64.StdEncoding.DecodeString(aws.ToString(in.ClientContext))
	if err != nil {
		t.Fatalf("decoding client context: %v", err)
	}
	var clientContext struct {
		Custom map[string]string `json:"custom"`
	}
	if err := json.Unmarshal(decoded, &clientContext); err != nil || clientContext.Custom["isHealth"] != "true" {
		t.Fatalf("client context = %s, err=%v, want custom.isHealth=true", decoded, err)
	}
}

func TestValidateHealthResponse(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		wantErr bool
	}{
		{name: "success", payload: `{"statusCode":200}`},
		{name: "not found", payload: `{"statusCode":404}`, wantErr: true},
		{name: "server error", payload: `{"statusCode":500}`, wantErr: true},
		{name: "missing status", payload: `{"body":"ok"}`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateHealthResponse([]byte(tt.payload), true, "104")
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateHealthResponse() error = %v, wantErr=%t", err, tt.wantErr)
			}
		})
	}
	if err := validateHealthResponse([]byte(`{"body":"ok"}`), false, "104"); err != nil {
		t.Fatalf("non-HTTP health response failed: %v", err)
	}
}

func TestMetricDimensionsIncludeAliasResource(t *testing.T) {
	dimensions := metricDimensions("platform-test-dev-tracehttp", "live", "104")
	want := [][2]string{
		{"FunctionName", "platform-test-dev-tracehttp"},
		{"ExecutedVersion", "104"},
		{"Resource", "platform-test-dev-tracehttp:live"},
	}
	if len(dimensions) != len(want) {
		t.Fatalf("dimension count = %d, want %d", len(dimensions), len(want))
	}
	for i, pair := range want {
		if got := [2]string{aws.ToString(dimensions[i].Name), aws.ToString(dimensions[i].Value)}; got != pair {
			t.Errorf("dimension %d = %#v, want %#v", i, got, pair)
		}
	}
}

func TestDefaultRolloutConfig(t *testing.T) {
	cfg := DefaultRolloutConfig()
	if got, want := cfg.Steps, []int{10, 50, 100}; !equalSteps(got, want) {
		t.Errorf("rollout steps = %v, want %v", got, want)
	}
	if cfg.Interval != 3*time.Minute || cfg.Bake != 3*time.Minute {
		t.Errorf("timings = interval %s bake %s, want 3m each", cfg.Interval, cfg.Bake)
	}
	if cfg.EvaluationWindow != 2*time.Minute || cfg.MetricsDelay != time.Minute {
		t.Errorf("metrics window=%s delay=%s, want 2m and 1m", cfg.EvaluationWindow, cfg.MetricsDelay)
	}
}

func TestMetricWindowUsesDelayedData(t *testing.T) {
	now := time.Date(2026, time.September, 7, 19, 50, 0, 0, time.UTC)
	start, end := metricWindow(now, 2*time.Minute, time.Minute)
	if want := now.Add(-3 * time.Minute); !start.Equal(want) {
		t.Errorf("start = %s, want %s", start, want)
	}
	if want := now.Add(-time.Minute); !end.Equal(want) {
		t.Errorf("end = %s, want %s", end, want)
	}
}

func TestRolloutTrafficClasses(t *testing.T) {
	cfg := DefaultRolloutConfig()
	metrics := versionMetrics{Errors: 0, Invocations: 0, InvocationDatapoints: 0}
	if rolloutFailed(metrics, cfg, true) {
		t.Fatal("empty low traffic should pass")
	}
	if !rolloutFailed(metrics, cfg, false) {
		t.Fatal("empty normal traffic should fail")
	}
}

func equalSteps(left, right []int) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
