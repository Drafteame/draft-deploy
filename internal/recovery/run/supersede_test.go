package run

import (
	"context"
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// fakeGit knows the history as a parent chain: parents["c3"] = "c2" means c2 is the parent of c3. A commit it does not know is
// missing from the clone (a shallow checkout): the question cannot be answered.
type fakeGit struct{ parents map[string]string }

func (g fakeGit) known(c string) bool {
	if _, ok := g.parents[c]; ok {
		return true
	}
	for _, p := range g.parents {
		if p == c {
			return true
		}
	}
	return false
}

func (g fakeGit) IsAncestor(_ context.Context, a, d string) (bool, error) {
	if !g.known(a) || !g.known(d) {
		return false, errors.New("fatal: Not a valid commit name (shallow clone)")
	}
	for c := d; c != ""; c = g.parents[c] {
		if c == a {
			return true, nil
		}
	}
	return false, nil
}

type fakeLedger struct {
	state model.State
	ops   map[int64]model.Op // by closed generation
}

func (l fakeLedger) GetState(context.Context, string) (model.State, error) { return l.state, nil }
func (l fakeLedger) ListOpsClosedAt(_ context.Context, _ string, g int64) ([]model.Op, error) {
	if op, ok := l.ops[g]; ok {
		return []model.Op{op}, nil
	}
	return nil, nil
}

func deployOp(sha string, status model.OpStatus) model.Op {
	return model.Op{Kind: model.OpKindDeploy, Status: status, ReleaseSHA: sha}
}

func TestSupersede(t *testing.T) {
	git := fakeGit{parents: map[string]string{"c3": "c2", "c2": "c1", "c1": "", "side": "c1"}}
	ledger := func(live string) fakeLedger {
		return fakeLedger{state: model.State{Generation: 5}, ops: map[int64]model.Op{5: deployOp(live, model.OpSucceeded)}}
	}
	for _, tc := range []struct {
		name       string
		l          fakeLedger
		g          Git
		mine       string
		strict     bool
		allowOlder bool
		want       Verdict
		warn       bool
	}{
		{"live is built on mine", ledger("c3"), git, "c1", false, false, VerdictSuperseded, false},
		{"mine is newer than live", ledger("c1"), git, "c3", false, false, VerdictNewer, false},
		{"same commit before the lease: the deploy still runs", ledger("c2"), git, "c2", false, false, VerdictProceed, false},
		{"same commit on the way out of a stale package", ledger("c2"), git, "c2", true, false, VerdictSuperseded, false},
		{"diverged histories cannot be ordered", ledger("side"), git, "c3", false, false, VerdictProceed, true},
		{"shallow clone: the live commit is not there", ledger("c9"), git, "c3", false, false, VerdictProceed, true},
		{"no git at all", ledger("c3"), nil, "c1", false, false, VerdictProceed, false},
		{"a deliberate deploy of an older commit", ledger("c3"), git, "c1", false, true, VerdictProceed, false},
		{"a rolled back close is skipped: the commit before it is live", fakeLedger{state: model.State{Generation: 5},
			ops: map[int64]model.Op{5: deployOp("c3", model.OpRolledBack), 4: deployOp("c1", model.OpSucceeded)}}, git, "c2", false, false, VerdictNewer, false},
		{"the newest closer is an adoption: nothing recorded to compare", fakeLedger{state: model.State{Generation: 5},
			ops: map[int64]model.Op{5: {Kind: model.OpKindAdopt, Status: model.OpAdopted}}}, git, "c1", false, false, VerdictProceed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var g Git = tc.g
			if tc.g == nil {
				g = nil
			}
			d, err := Supersede(t.Context(), tc.l, g, "pk", tc.mine, tc.strict, tc.allowOlder)
			if err != nil {
				t.Fatal(err)
			}
			if d.Verdict != tc.want || (d.Warning != "") != tc.warn {
				t.Fatalf("decision = %+v, want verdict %d and warning %v", d, tc.want, tc.warn)
			}
		})
	}
}
