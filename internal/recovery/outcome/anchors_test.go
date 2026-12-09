package outcome

import "testing"

// Every outcome of the catalog has the anchor of its heading in the docs, and the Runbook link is the published page with it.
func TestEveryOutcomeHasAnAnchor(t *testing.T) {
	seen := map[string]ID{}
	for id := range catalog {
		a := anchors[id]
		if a == "" {
			t.Errorf("outcome %s has no anchor", id)
			continue
		}
		if other, dup := seen[a]; dup {
			t.Errorf("outcomes %s and %s share the anchor %q", id, other, a)
		}
		seen[a] = id
		want := DefaultDocsBase + "/platform-engineering/services/draft-deploy/read-a-result#" + a
		if got := Build(id, Facts{Service: "svc", Stage: "dev"}, 1, nil, nil, Env{}).Links.Runbook; got != want {
			t.Errorf("%s runbook link = %q, want %q", id, got, want)
		}
	}
	for id := range anchors {
		if _, ok := catalog[id]; !ok {
			t.Errorf("anchor for %s, which is not in the catalog", id)
		}
	}
}
