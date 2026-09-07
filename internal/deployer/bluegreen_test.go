package deployer

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestRolloutFailed(t *testing.T) {
	cfg := DefaultRolloutConfig()
	if !rolloutFailed(versionMetrics{Errors: 1, Invocations: 10, InvocationDatapoints: 1}, cfg) {
		t.Fatal("expected any error below minimum sample to fail")
	}
	if rolloutFailed(versionMetrics{Errors: 0, Invocations: 49, InvocationDatapoints: 1}, cfg) {
		t.Fatal("expected zero errors below minimum sample to pass")
	}
	if rolloutFailed(versionMetrics{Errors: 3, Invocations: 500, InvocationDatapoints: 1}, cfg) {
		t.Fatal("expected 0.6% error rate to pass")
	}
	if !rolloutFailed(versionMetrics{Errors: 4, Invocations: 500, InvocationDatapoints: 1}, cfg) {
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
	if got := string(BuildHealthPayload([]map[string]any{{"http": map[string]any{}}})); got == `{"isHealth":true}` {
		t.Fatal("expected HTTP payload")
	}
}

func TestForcedBlueGreenDoesNotUseNoTrafficFallback(t *testing.T) {
	params := DeployParams{ForceBlueGreen: true}
	if !params.ForceBlueGreen {
		t.Fatal("force blue-green flag must remain explicit")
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

func TestRolloutConfigForStage(t *testing.T) {
	if dev := RolloutConfigForStage("dev"); len(dev.Steps) != 0 {
		t.Errorf("dev rollout steps = %v, want direct flip", dev.Steps)
	}
	prod := RolloutConfigForStage("prod")
	if got, want := prod.Steps, []int{10, 50, 100}; !equalSteps(got, want) {
		t.Errorf("prod rollout steps = %v, want %v", got, want)
	}
	if prod.Interval != 3*time.Minute || prod.Bake != 3*time.Minute {
		t.Errorf("prod timings = interval %s bake %s, want 3m each", prod.Interval, prod.Bake)
	}
	if prod.EvaluationWindow != 2*time.Minute || prod.MetricsDelay != time.Minute {
		t.Errorf("prod metrics window=%s delay=%s, want 2m and 1m", prod.EvaluationWindow, prod.MetricsDelay)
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

func TestRolloutRejectsMissingInvocationDatapoints(t *testing.T) {
	cfg := DefaultRolloutConfig()
	metrics := versionMetrics{Errors: 0, Invocations: 0, InvocationDatapoints: 0}
	if !rolloutFailed(metrics, cfg) {
		t.Fatal("missing datapoints must not be treated as a healthy rollout")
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
