package planner

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The one-line drift names the function, the field and both values, bounds the values and the number of fields, and never
// carries an env value.
func TestDriftSummary(t *testing.T) {
	e := &DriftError{Report: DriftReport{Drifts: []Drift{
		{Function: "launchgame", Field: "alias.routing", Baseline: "1331=1", Observed: "1332=1"},
		{Function: "launchgame", Field: "code.publishedSha256", Baseline: "gUQJfzy/2VjwbFut+nU3CtSP4YSPATAZFOP7uXkPHRE=", Observed: "UWnhe2i6ButYN3uoH4VwQxkAZ0it8CNvEQ8MnSlY7rA="},
	}}}
	want := "2 field(s) changed outside draft-deploy: launchgame alias.routing 1331=1 → 1332=1; launchgame code.publishedSha256 gUQJfzy/2VjwbFut… → UWnhe2i6ButYN3uo…"
	if got := e.Summary(); got != want {
		t.Fatalf("summary = %q\nwant      %q", got, want)
	}
	if e.FirstFunction() != "launchgame" {
		t.Fatalf("first function = %q", e.FirstFunction())
	}

	many := &DriftError{Report: DriftReport{Drifts: []Drift{
		{Function: "a", Field: "f1", Baseline: "1", Observed: "2"}, {Function: "b", Field: "f2", Baseline: "1", Observed: "2"},
		{Function: "c", Field: "f3", Baseline: "1", Observed: "2"}, {Function: "d", Field: "f4", Baseline: "1", Observed: "2"},
		{Function: "e", Field: "f5", Baseline: "1", Observed: "2"},
	}}}
	got := many.Summary()
	if !strings.HasPrefix(got, "5 field(s) changed outside draft-deploy: a f1 1 → 2; b f2") || !strings.HasSuffix(got, "; and 2 more") || strings.Contains(got, "d f4") {
		t.Fatalf("summary of many = %q", got)
	}

	env := &DriftError{Report: DriftReport{Drifts: []Drift{{Function: "a", Field: "env.values", Baseline: "(set)", Observed: "(set)", Sensitive: true}}}}
	if got := env.Summary(); strings.Contains(got, "(set)") || !strings.Contains(got, "changed (value not shown)") {
		t.Fatalf("summary of an env drift = %q", got)
	}
}

// A value is cut on a character, never in the middle of one.
func TestDriftShortKeepsCharactersWhole(t *testing.T) {
	got := driftShort(strings.Repeat("ñ", 20))
	if want := strings.Repeat("ñ", driftValueMax) + "…"; got != want {
		t.Fatalf("driftShort = %q, want %q", got, want)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("driftShort = %q is not valid UTF-8", got)
	}
}
