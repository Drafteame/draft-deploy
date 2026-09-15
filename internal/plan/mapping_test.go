package plan

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
)

func TestCompareAPIMapping(t *testing.T) {
	desired := httpapi.MappingSpec{DomainName: "api.dev.example", Key: "platform-test", APIID: "api-1", Stage: "$default"}
	for _, test := range []struct {
		name   string
		state  []httpapi.ObservedMapping
		action Action
	}{
		{"missing", nil, Create},
		{"same", []httpapi.ObservedMapping{{Key: "platform-test", APIID: "api-1", Stage: "$default"}}, ""},
		{"conflict", []httpapi.ObservedMapping{{ID: "mapping-1", Key: "platform-test", APIID: "api-2", Stage: "$default"}}, Conflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			changes, warnings := CompareAPIMapping(desired, test.state)
			if test.action == "" {
				if len(changes) != 0 || len(warnings) != 0 {
					t.Fatalf("matching mapping produced changes=%#v warnings=%#v", changes, warnings)
				}
				return
			}
			if len(changes) != 1 || changes[0].Action != test.action {
				t.Fatalf("changes = %#v, want %q", changes, test.action)
			}
			if test.action == Conflict && len(warnings) != 1 {
				t.Fatalf("warnings = %#v, want conflict warning", warnings)
			}
		})
	}
}
