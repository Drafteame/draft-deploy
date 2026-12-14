package plan

import (
	"strings"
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

// The conflict warning names the key, the domain and the API that owns it (id and name when the name is known).
func TestCompareAPIMappingConflictNamesTheOwner(t *testing.T) {
	desired := httpapi.MappingSpec{DomainName: "api-origin.dev.example", Key: "orders", APIID: "api-1", Stage: "$default"}
	for name, tc := range map[string]struct {
		observed httpapi.ObservedMapping
		want     string
	}{
		"with name": {httpapi.ObservedMapping{Key: "orders", APIID: "api-2", APIName: "dev-orders-legacy", Stage: "$default"}, "API api-2 (dev-orders-legacy)"},
		"id only":   {httpapi.ObservedMapping{Key: "orders", APIID: "api-2", Stage: "$default"}, "API api-2 stage"},
	} {
		t.Run(name, func(t *testing.T) {
			_, warnings := CompareAPIMapping(desired, []httpapi.ObservedMapping{tc.observed})
			if len(warnings) != 1 || warnings[0].Code != MappingConflictCode {
				t.Fatalf("warnings = %#v", warnings)
			}
			for _, part := range []string{`mapping key "orders"`, "api-origin.dev.example", tc.want} {
				if !strings.Contains(warnings[0].Message, part) {
					t.Errorf("message %q lacks %q", warnings[0].Message, part)
				}
			}
		})
	}
}

// A new owned API (no id yet) that wants a key somebody holds is a conflict too.
func TestCompareAPIMappingConflictWhenTheAPIDoesNotExistYet(t *testing.T) {
	desired := httpapi.MappingSpec{DomainName: "api-origin.dev.example", Key: "orders", Stage: "$default"}
	changes, warnings := CompareAPIMapping(desired, []httpapi.ObservedMapping{{Key: "orders", APIID: "api-2", Stage: "$default"}})
	if len(changes) != 1 || changes[0].Action != Conflict || len(warnings) != 1 {
		t.Fatalf("changes %#v warnings %#v", changes, warnings)
	}
}
