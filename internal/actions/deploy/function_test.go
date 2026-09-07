package deploy

import "testing"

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
