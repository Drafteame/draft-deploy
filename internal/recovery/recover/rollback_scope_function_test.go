package recover

import (
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// publishOutOfBand publishes a new version of a function nobody of the operation touched (code first: Lambda publishes nothing for an
// unchanged $LATEST) and returns it. The alias stays where it was.
func (f *rbFx) publishOutOfBand(key string) string {
	f.t.Helper()
	name := aws.String(rbName(key))
	if _, err := f.lam.UpdateFunctionCode(f.t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: name, ZipFile: []byte("out-of-band-" + key)}); err != nil {
		f.t.Fatal(err)
	}
	pub, err := f.lam.PublishVersion(f.t.Context(), &lambda.PublishVersionInput{FunctionName: name})
	if err != nil {
		f.t.Fatal(err)
	}
	return aws.ToString(pub.Version)
}

// closedBaseline is the baseline rollback left for generation 2.
func (f *rbFx) closedBaseline(t *testing.T) model.Snapshot {
	t.Helper()
	st := f.state()
	doc, err := f.bl.Get(t.Context(), "svc", "dev", baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	return doc.Snapshot
}

// A --function operation has a FUNCTION row only for its own functions: rollback restores those and nothing else, and what it
// closes with carries the rest of the previous baseline over as it was (it observed nothing of them).
func TestRollbackOfAFunctionScopedOperationRestoresItsScopeAndCarriesTheRestOver(t *testing.T) {
	f := newRBFx(t, "a", "b", "c")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	f.block()
	out := f.publishOutOfBand("b") // b is out of the scope: the observation of b would now list another version
	moves := f.lam.CallCount("UpdateAlias")
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if n := f.lam.CallCount("UpdateAlias"); n != moves+1 {
		t.Fatalf("UpdateAlias called %d times by the rollback, want exactly 1 (a's)", n-moves)
	}
	if f.aliasVersion("a") != "1" || f.aliasVersion("b") != "1" || f.aliasVersion("c") != "1" {
		t.Fatalf("aliases a=%s b=%s c=%s, want all on version 1", f.aliasVersion("a"), f.aliasVersion("b"), f.aliasVersion("c"))
	}
	if !slices.Equal(res.Restored, []string{rbName("a")}) {
		t.Fatalf("restored %v, want only a", res.Restored)
	}
	got := f.closedBaseline(t)
	for _, k := range []string{"a", "b", "c"} {
		if _, ok := got.Functions[k]; !ok {
			t.Fatalf("the closed baseline lost function %s: %v", k, got.Functions)
		}
	}
	for _, k := range []string{"b", "c"} {
		if !slices.Equal(got.Functions[k].Versions, f.baseSnap.Functions[k].Versions) {
			t.Fatalf("function %s of the closed baseline lists versions %v, want the carried ones %v (the scope was a only; %s is version %s)",
				k, got.Functions[k].Versions, f.baseSnap.Functions[k].Versions, rbName("b"), out)
		}
	}
}

// An operation with no FUNCTION row at all has no scope to narrow to: rollback observes the whole baseline.
func TestRollbackOfAnOperationWithoutFunctionRowsObservesTheWholeBaseline(t *testing.T) {
	f := newRBFx(t, "a", "b")
	f.startDeploy(map[string]model.Classification{})
	f.block()
	f.publishOutOfBand("b")
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	got := f.closedBaseline(t)
	if len(got.Functions["b"].Versions) != 2 {
		t.Fatalf("function b of the closed baseline lists %v, want what rollback observed (versions 1 and the out of band one)", got.Functions["b"].Versions)
	}
}

// A function whose ledger only ever moved its alias to its own previous version has nothing to put back: it is not restored,
// and nothing is moved for it.
func TestRollbackDoesNotRestoreAFunctionThatOnlyMovedToItsPreviousVersion(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.step(model.StepUpdateAlias, model.StepConfirmed, map[string]any{"alias": "live", "blue": "", "from": "1", "function": rbName("a"), "greenPercent": 100, "version": "1"})
	f.block()
	moves := f.lam.CallCount("UpdateAlias")
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if len(res.Restored) != 0 || f.lam.CallCount("UpdateAlias") != moves {
		t.Fatalf("restored %v with %d UpdateAlias calls: the alias never left its previous version", res.Restored, f.lam.CallCount("UpdateAlias")-moves)
	}
}

// The pool of the restores is bounded by the input, never above 25, and a value that is not positive means the default.
func TestRollbackConcurrencyIsBounded(t *testing.T) {
	for in, want := range map[int]int{-3: 10, 0: 10, 1: 1, 7: 7, 25: 25, 26: 25, 100: 25} {
		if got := (RollbackInput{Concurrency: in}).concurrency(); got != want {
			t.Errorf("Concurrency %d: pool of %d, want %d", in, got, want)
		}
	}
}
