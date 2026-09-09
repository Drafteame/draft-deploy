package deployer

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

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
	if got := string(BuildHealthPayload(nil)); got != `{"isHealth":true}` {
		t.Fatalf("unexpected plain payload: %s", got)
	}
	if got := string(BuildHealthPayload([]map[string]any{{"sqs": map[string]any{}}})); got == `{"isHealth":true}` {
		t.Fatal("expected SQS payload")
	}
	if got := string(BuildHealthPayload([]map[string]any{{"http": map[string]any{}}})); got != `{"isHealth":true}` {
		t.Fatalf("unexpected HTTP payload: %s", got)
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
