package deploy

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/deployer"
)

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
