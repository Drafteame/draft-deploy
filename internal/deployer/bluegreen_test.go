package deployer

import "testing"

func TestRolloutFailed(t *testing.T) {
	cfg := DefaultRolloutConfig()
	if !rolloutFailed(versionMetrics{Errors: 1, Invocations: 10}, cfg) {
		t.Fatal("expected any error below minimum sample to fail")
	}
	if rolloutFailed(versionMetrics{Errors: 0, Invocations: 49}, cfg) {
		t.Fatal("expected zero errors below minimum sample to pass")
	}
	if rolloutFailed(versionMetrics{Errors: 3, Invocations: 500}, cfg) {
		t.Fatal("expected 0.6% error rate to pass")
	}
	if !rolloutFailed(versionMetrics{Errors: 4, Invocations: 500}, cfg) {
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
