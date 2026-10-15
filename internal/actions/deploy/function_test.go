package deploy

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/deployer"
)

func TestParseRolloutSteps(t *testing.T) {
	got, err := parseRolloutSteps("5, 10, 15, 20")
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{5, 10, 15, 20}; !equalInts(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	for _, value := range []string{"", "5,5", "20,10", "101", "five"} {
		if _, err := parseRolloutSteps(value); err == nil {
			t.Errorf("parseRolloutSteps(%q) should fail", value)
		}
	}
}

func TestBuildRolloutPolicyKeepsDefaultsAndAppliesOverrides(t *testing.T) {
	policy, err := buildRolloutPolicy(Options{RolloutSteps: "5,10,15,20", StepSeconds: 2, BakeSeconds: 400, ErrorThreshold: 0.01, MinInvocations: 3, EvaluationSeconds: 4, MetricsDelaySeconds: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !equalInts(policy.Steps, []int{5, 10, 15, 20}) || policy.Interval != 2*time.Second || policy.Bake != 400*time.Second || policy.ErrorRateThreshold != 0.01 || policy.MinInvocations != 3 || policy.EvaluationWindow != 4*time.Second || policy.MetricsDelay != time.Second {
		t.Fatalf("unexpected rollout policy: %+v", policy)
	}
	defaultPolicy, err := buildRolloutPolicy(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !equalInts(defaultPolicy.Steps, []int{10, 50, 100}) || defaultPolicy.Interval != 3*time.Minute || defaultPolicy.Bake != 3*time.Minute {
		t.Fatalf("defaults changed: %+v", defaultPolicy)
	}
}

func TestBuildRolloutPolicyRejectsUnsafeValues(t *testing.T) {
	for _, opts := range []Options{
		{ErrorThreshold: 5, ErrorThresholdSet: true},
		{ErrorThreshold: math.NaN(), ErrorThresholdSet: true},
		{ErrorThreshold: math.Inf(1), ErrorThresholdSet: true},
		{ErrorThreshold: -0.1, ErrorThresholdSet: true},
		{StepSeconds: 30, StepSecondsSet: true, MetricsDelaySeconds: 60, MetricsDelaySecondsSet: true},
		{BakeSeconds: 10, BakeSecondsSet: true, EvaluationSeconds: 20, EvaluationSecondsSet: true, MetricsDelaySeconds: 10, MetricsDelaySecondsSet: true},
		{StepSeconds: 0, StepSecondsSet: true},
		{EvaluationSeconds: 0, EvaluationSecondsSet: true},
	} {
		if _, err := buildRolloutPolicy(opts); err == nil {
			t.Errorf("buildRolloutPolicy(%+v) should fail", opts)
		}
	}
	policy, err := buildRolloutPolicy(Options{ErrorThresholdSet: true, ErrorThreshold: 0})
	if err != nil || policy.ErrorRateThreshold != 0 {
		t.Fatalf("explicit zero threshold = %v, err=%v", policy, err)
	}
}

func equalInts(left, right []int) bool {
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

func TestHasHTTPEvent(t *testing.T) {
	tests := []struct {
		name   string
		events []map[string]any
		want   bool
	}{
		{name: "HTTP API", events: []map[string]any{{"httpApi": map[string]any{}}}, want: true},
		{name: "REST API", events: []map[string]any{{"http": map[string]any{}}}, want: true},
		{name: "SQS", events: []map[string]any{{"sqs": map[string]any{}}}, want: false},
		{name: "mixed", events: []map[string]any{{"sqs": map[string]any{}}, {"http": map[string]any{}}}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasHTTPEvent(tt.events); got != tt.want {
				t.Fatalf("hasHTTPEvent() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestHealthSupported(t *testing.T) {
	httpAPI := []map[string]any{{"httpApi": map[string]any{"path": "/health", "method": "GET"}}}
	sqs := []map[string]any{{"sqs": map[string]any{}}}
	schedule := []map[string]any{{"schedule": map[string]any{}}}

	tests := []struct {
		name             string
		events           []map[string]any
		engineHandler    bool
		decoratorHandler bool
		want             bool
	}{
		{name: "HTTP API without framework marker", events: httpAPI, want: true},
		{name: "engine schedule handler", events: schedule, engineHandler: true, want: true},
		{name: "decorators schedule handler", events: schedule, decoratorHandler: true, want: true},
		{name: "plain SQS handler", events: sqs, want: true},
		{name: "plain handler without events", want: true},
		{name: "plain schedule handler", events: schedule, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := healthSupported(tt.events, tt.engineHandler, tt.decoratorHandler); got != tt.want {
				t.Fatalf("healthSupported() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestHandlerFrameworkDetection(t *testing.T) {
	sourceDir := func(imports string) string {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "handler"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "handler", "bootstrap.go"), []byte(imports), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	tests := []struct {
		name          string
		imports       string
		wantEngine    bool
		wantDecorator bool
	}{
		{name: "framev2 engine", imports: `import "github.com/Drafteame/api/projects/framev2/engine/lambda"`, wantEngine: true},
		{name: "decorators", imports: `import "github.com/Drafteame/api/pkg/lambda/decorators"`, wantDecorator: true},
		{name: "health decorator", imports: `import "github.com/Drafteame/api/pkg/lambda/decorators/health"`, wantDecorator: true},
		{name: "no framework", imports: `import "github.com/aws/aws-lambda-go/lambda"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := sourceDir(tt.imports)
			if got := usesFramev2Engine(dir); got != tt.wantEngine {
				t.Fatalf("usesFramev2Engine() = %t, want %t", got, tt.wantEngine)
			}
			if got := usesHealthDecorator(dir); got != tt.wantDecorator {
				t.Fatalf("usesHealthDecorator() = %t, want %t", got, tt.wantDecorator)
			}
		})
	}
}

func TestValidateHealthPolicy(t *testing.T) {
	tests := []struct {
		name              string
		strategy          deployer.RolloutStrategy
		healthEnabled     bool
		allowUnsafeDeploy bool
		wantErr           bool
	}{
		{name: "direct without healthcheck", strategy: deployer.RolloutStrategyDirect},
		{name: "gradual with healthcheck", strategy: deployer.RolloutStrategyGradual, healthEnabled: true},
		{name: "gradual unsafe exception", strategy: deployer.RolloutStrategyGradual, allowUnsafeDeploy: true},
		{name: "gradual without healthcheck", strategy: deployer.RolloutStrategyGradual, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateHealthPolicy(tt.strategy, tt.healthEnabled, tt.allowUnsafeDeploy)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateHealthPolicy() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}
