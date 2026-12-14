package plan

import (
	"bytes"
	"strings"
	"testing"
)

func TestSortIsDeterministic(t *testing.T) {
	r := Result{Changes: []Change{
		{Resource: ResourceIdentity{Type: "Lambda", Name: "b"}, Diffs: []Difference{{Field: "z"}, {Field: "a"}}},
		{Resource: ResourceIdentity{Type: "HTTP route", Name: "GET /x"}},
		{Resource: ResourceIdentity{Type: "Lambda", Name: "a"}},
	}}
	r.Sort()
	if got := r.Changes[0].Resource.Name; got != "GET /x" {
		t.Fatalf("first resource = %q", got)
	}
	if got := r.Changes[2].Diffs[0].Field; got != "a" {
		t.Fatalf("first field = %q", got)
	}
}

func TestActions(t *testing.T) {
	for _, action := range []Action{Create, Update, Delete, Conflict} {
		if !action.Valid() {
			t.Fatalf("%q should be valid", action)
		}
	}
	if Action("MATCH").Valid() {
		t.Fatal("MATCH should not be valid")
	}
}

func TestRenderRedactsEnvironmentValues(t *testing.T) {
	result := Result{Changes: []Change{{Diffs: []Difference{{Field: "environment", Observed: map[string]string{"TOKEN": "super-secret"}, Desired: map[string]string{"TOKEN": "new-secret"}}}}}}
	var human bytes.Buffer
	if err := WriteHuman(&human, result); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(human.String(), "secret") {
		t.Fatalf("secret leaked in human output: %s", human.String())
	}
	var encoded bytes.Buffer
	if err := WriteJSON(&encoded, result); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(encoded.String(), "secret") {
		t.Fatalf("secret leaked in JSON output: %s", encoded.String())
	}
}

func TestRenderListsSkippedFunctions(t *testing.T) {
	result := Result{Header: Header{Stage: "prod"}, SkippedFunctions: []string{"valkeyload"}}
	var human, encoded bytes.Buffer
	if err := WriteHuman(&human, result); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "Skipped (disabled for stage prod): valkeyload") {
		t.Fatalf("human output: %s", human.String())
	}
	if err := WriteJSON(&encoded, result); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(encoded.String(), `"skippedFunctions"`) {
		t.Fatalf("JSON output: %s", encoded.String())
	}
	var none bytes.Buffer
	if err := WriteJSON(&none, Result{}); err != nil || strings.Contains(none.String(), "skippedFunctions") {
		t.Fatalf("an empty list must be omitted: %s %v", none.String(), err)
	}
}
