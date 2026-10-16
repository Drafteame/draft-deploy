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
	const (
		engine     = `"github.com/Drafteame/api/projects/framev2/engine/lambda"`
		decorators = `"github.com/Drafteame/api/pkg/lambda/decorators"`
		health     = `"github.com/Drafteame/api/pkg/lambda/decorators/health"`
		plain      = `"github.com/aws/aws-lambda-go/lambda"`
	)
	main := "package main\n\nimport " + plain + "\n"
	handler := func(header, imp string) string {
		return header + "package handler\n\nimport _ " + imp + "\n"
	}

	tests := []struct {
		name          string
		files         map[string]string
		buildTags     string
		wantEngine    bool
		wantDecorator bool
	}{
		{name: "framev2 engine", files: map[string]string{"handler/bootstrap.go": handler("", engine)}, wantEngine: true},
		{name: "decorators", files: map[string]string{"handler/bootstrap.go": handler("", decorators)}, wantDecorator: true},
		{name: "health decorator", files: map[string]string{"handler/bootstrap.go": handler("", health)}, wantDecorator: true},
		{name: "no framework", files: map[string]string{"handler/bootstrap.go": handler("", plain)}},
		{name: "import only in a comment", files: map[string]string{"handler/bootstrap.go": "package handler\n\n// uses " + decorators + "\nimport _ " + plain + "\n"}},
		{name: "import only in a test file", files: map[string]string{
			"handler/bootstrap.go":      handler("", plain),
			"handler/bootstrap_test.go": handler("", health),
		}},
		{name: "import in a file excluded by build tags", buildTags: "lambda.norpc", files: map[string]string{
			"handler/bootstrap.go":      handler("", plain),
			"handler/bootstrap_otel.go": handler("//go:build otel\n\n", decorators),
		}},
		{name: "import in a file included by build tags", buildTags: "lambda.norpc,otel", files: map[string]string{
			"handler/bootstrap.go":      handler("//go:build !otel\n\n", plain),
			"handler/bootstrap_otel.go": handler("//go:build otel\n\n", decorators),
		}, wantDecorator: true},
		{name: "import only in testdata", files: map[string]string{"handler/testdata/fixture.go": handler("", decorators)}},
		{name: "similarly named package", files: map[string]string{"handler/bootstrap.go": handler("", `"github.com/acme/pkg/lambda/decoratorsx"`)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.files["main.go"] = main
			for name, content := range tt.files {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			imports := handlerImports(dir, "arm64", tt.buildTags)
			if got := usesFramev2Engine(imports); got != tt.wantEngine {
				t.Fatalf("usesFramev2Engine() = %t, want %t (imports %v)", got, tt.wantEngine, imports)
			}
			if got := usesHealthDecorator(imports); got != tt.wantDecorator {
				t.Fatalf("usesHealthDecorator() = %t, want %t (imports %v)", got, tt.wantDecorator, imports)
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
