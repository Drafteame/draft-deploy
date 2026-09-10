package httpapi

import "testing"

func TestCompareMapping(t *testing.T) {
	desired := MappingSpec{DomainName: "api.dev.example", Key: "platform-test", APIID: "api-1", Stage: "$default"}
	for _, test := range []struct {
		name     string
		observed *ObservedMapping
		want     MappingDecision
	}{
		{"missing", nil, MappingCreate},
		{"same", &ObservedMapping{Key: "platform-test", APIID: "api-1", Stage: "$default"}, MappingNoop},
		{"different api", &ObservedMapping{Key: "platform-test", APIID: "api-2", Stage: "$default"}, MappingConflict},
		{"different stage", &ObservedMapping{Key: "platform-test", APIID: "api-1", Stage: "dev"}, MappingConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := CompareMapping(desired, test.observed); got != test.want {
				t.Fatalf("CompareMapping() = %q, want %q", got, test.want)
			}
		})
	}
}
