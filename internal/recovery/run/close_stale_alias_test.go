package run

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
)

// The observation at the close reads the alias right after the move, and AWS can still show the
// version the alias served before the deploy. The close re-reads until the alias serves the new
// version, and the job log says so.
func TestExecuteSettlesAStaleAliasReadAtTheFinalCheck(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := e.finalObserve(func(s *model.Snapshot) {
		fs := s.Functions["a"]
		fs.AliasRouting = map[string]float64{"1": 1}
		s.Functions["a"] = fs
	})(e.execDeps())
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if !containsWarning(res.Warnings, "alias of a settled after") {
		t.Fatalf("warnings = %v, want the line that says the alias of a settled after re-reads", res.Warnings)
	}
	al, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names["a"]), Name: aws.String("live")})
	if err != nil || aws.ToString(al.FunctionVersion) != "2" {
		t.Fatalf("alias of a = %+v, err %v, want version 2", al, err)
	}
}

// firstFinalObserve edits the first observation that the close makes after the move (the only one of
// the run that goes through Deps.Observe after the publish; the verifier takes its own reads).
func (e *env) firstFinalObserve(edit func(*model.Snapshot)) func(Deps) Deps {
	return func(d Deps) Deps {
		published := e.lam.CallCount("PublishVersion")
		base := d.Observe
		edited := false
		d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
			snap, err := base(ctx, aliasName, targets)
			if err == nil && !edited && e.lam.CallCount("PublishVersion") > published {
				edited = true
				edit(&snap)
			}
			return snap, err
		}
		return d
	}
}

// provisionedMove seeds a function whose alias has provisioned concurrency, and starts a deploy that
// moves the alias: the package asks for the same concurrency, so the move re-provisions it.
func provisionedMove(t *testing.T, e *env, edit func(*model.Snapshot)) *Session {
	t.Helper()
	e.serverlessFn("a", "code-a")
	e.seedServiceWithPC(2)
	e.lam.SetWeightedAfterMove(1, 1)
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	d := e.firstFinalObserve(edit)(e.execDeps())
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	return s
}

// The close reads the alias of a provisioned function while the move shows its routing between the
// old version and the new one, and the provisioned concurrency already reads READY. That is not a
// failed deploy: the close waits for the routing to settle and writes the baseline from the settled
// observation, with the RevisionIds of after the move.
func TestExecuteWaitsForTheRoutingOfAProvisionedAliasMoveAtTheClose(t *testing.T) {
	e := newEnv(t)
	s := provisionedMove(t, e, func(snap *model.Snapshot) {
		fs := snap.Functions["a"]
		fs.AliasRouting = map[string]float64{"1": 0.5, "2": 0.5}
		fs.ProvisionedStatus = "READY"
		snap.Functions["a"] = fs
	})
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("err = %v result %+v", err, res)
	}
	st, err := e.store.GetState(t.Context(), rPK)
	if err != nil || st.Generation != 2 {
		t.Fatalf("state %+v err %v", st, err)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	now, err := e.observe(t.Context(), "live", e.targets())
	if err != nil {
		t.Fatal(err)
	}
	got := doc.Snapshot.Functions["a"]
	if want := now.Functions["a"].Published.RevisionID; got.Published.RevisionID != want || want == "" {
		t.Fatalf("baseline RevisionId = %q, AWS has %q: the baseline is stale", got.Published.RevisionID, want)
	}
	if len(got.AliasRouting) != 1 || got.AliasRouting["2"] != 1 {
		t.Fatalf("baseline routing = %v, want only version 2", got.AliasRouting)
	}
}

// A version outside the two of the move, in the routing read at the close, is refused: it is not waited for.
func TestExecuteRefusesAForeignVersionInTheRoutingOfAProvisionedAliasMove(t *testing.T) {
	e := newEnv(t)
	s := provisionedMove(t, e, func(snap *model.Snapshot) {
		fs := snap.Functions["a"]
		fs.AliasRouting = map[string]float64{"99": 0.5, "2": 0.5}
		fs.ProvisionedStatus = "READY"
		snap.Functions["a"] = fs
	})
	_, err := s.Execute()
	if !errors.Is(err, ErrAliasMismatch) {
		t.Fatalf("err = %v, want ErrAliasMismatch", err)
	}
}
