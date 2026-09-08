package plan

import "testing"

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
	for _, action := range []Action{Create, Update, Delete} {
		if !action.Valid() {
			t.Fatalf("%q should be valid", action)
		}
	}
	if Action("MATCH").Valid() {
		t.Fatal("MATCH should not be valid")
	}
}
