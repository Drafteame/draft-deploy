package run

// DEV-943, end to end on the fakes of the testkit, through the real paths of every command involved: the deploy
// (Deploy: plan, rollout, prune, close), the revert (recover.Revert) and the store, on one service of two functions.
//
//	A live (generation 1) -> deploy B -> revert to A -> deploy C -> revert without target -> revert without target
//
// The last revert must be refused: the current generation was closed by a revert, so going to the one before it would
// bring the broken release back. Every step checks STATE, the baseline the OP row that closed the generation recorded
// (contract-16), the kinds and statuses of the operations (none BLOCKED) and, for the deploys, that the prune keeps what
// a default revert needs.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// seqAliases lists the live alias of a function from the fake (the stub of the other tests lists none, which would
// hide what the prune protects by alias).
type seqAliases struct{ lam *fakes.Lambda }

func (a seqAliases) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, _ ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	out, err := a.lam.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: in.FunctionName, Name: aws.String("live")})
	if err != nil {
		return &lambda.ListAliasesOutput{}, nil
	}
	return &lambda.ListAliasesOutput{Aliases: []lambdatypes.AliasConfiguration{{Name: aws.String("live"), FunctionVersion: out.FunctionVersion, RoutingConfig: out.RoutingConfig}}}, nil
}

type seqRun struct {
	t    *testing.T
	e    *env
	gh   *fakes.GitHub
	keep int
	runs int
}

// deploy prepares a package against the generation the service is at (what `prepare` does) and deploys it.
func (s *seqRun) deploy(tag string, sha string) (Report, error) {
	s.t.Helper()
	st := s.e.cbvState(s.t)
	h := s.e.uploadPkg(i64(st.generation), pkgFn{key: "a", code: "code-a-" + tag}, pkgFn{key: "b", code: "code-b-" + tag})
	in := withRequest(s.e.execInput(h, "x-"+tag), "req-"+tag)
	in.KeepVersions = s.keep
	in.ReleaseSHA = sha
	d := s.e.cbvDeps(cbvTraffic(0))
	d.Clients.Aliases = seqAliases{s.e.lam}
	return Deploy(s.t.Context(), d, in)
}

func (s *seqRun) revertDeps() recoverpkg.RevertDeps {
	return recoverpkg.RevertDeps{RollbackDeps: recoverpkg.RollbackDeps{
		Store: s.e.store, Baseline: s.e.bl, GitHub: s.gh, Clock: s.e.clk, Sleep: s.e.clk.Sleep,
		Observe: s.e.observe, // the observation of the deploy, so both write comparable baselines
		Clients: recoverpkg.RollbackClients{Lambda: s.e.lam, Reader: s.e.lam, Invoker: s.e.lam, Metrics: cbvTraffic(0), Aliases: seqAliases{s.e.lam}, Lifecycle: stubLister{}},
	}}
}

func (s *seqRun) revert(to int64) (recoverpkg.RevertResult, error) {
	s.t.Helper()
	s.runs++
	return recoverpkg.Revert(s.t.Context(), s.revertDeps(), recoverpkg.RevertInput{
		Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: "Drafteame/platform-test",
		Owner: s.e.owner("rv" + string(rune('0'+s.runs))), ToGeneration: to,
	})
}

// closedAt checks the ledger of one generation: the operation that closed it has the kind and status, and the
// baseline it recorded (key and sha256, contract-16) is the one STATE points at when it is the current generation,
// and reads back with its hash checked and holds that generation.
func (s *seqRun) closedAt(gen int64, kind model.OpKind, status model.OpStatus) model.Op {
	s.t.Helper()
	ops, err := s.e.store.ListOpsClosedAt(s.t.Context(), rPK, gen)
	if err != nil || len(ops) != 1 {
		s.t.Fatalf("generation %d: ops = %v, err = %v, want exactly the one that closed it", gen, ops, err)
	}
	op := ops[0]
	if op.Kind != kind || op.Status != status || op.ClosedGeneration != gen || op.BaseGeneration != gen-1 {
		s.t.Fatalf("generation %d: op = %s %s base %d closed %d, want %s %s base %d", gen, op.Kind, op.Status, op.BaseGeneration, op.ClosedGeneration, kind, status, gen-1)
	}
	if op.BaselineRef == "" || op.BaselineSHA256 == "" {
		s.t.Fatalf("generation %d: the op did not record its baseline (contract-16): %+v", gen, op)
	}
	doc, err := s.e.bl.Get(s.t.Context(), rService, rStage, baseline.Ref{URI: op.BaselineRef, SHA256: op.BaselineSHA256})
	if err != nil || doc.Generation != gen {
		s.t.Fatalf("generation %d: the recorded baseline reads back as %+v, %v", gen, doc.Generation, err)
	}
	return op
}

// state checks STATE: free, at generation gen, with the baseline of the op that closed it.
func (s *seqRun) state(gen int64) {
	s.t.Helper()
	st := s.e.cbvState(s.t)
	requireFree(s.t, st, gen)
	row, err := s.e.store.GetState(s.t.Context(), rPK)
	if err != nil {
		s.t.Fatal(err)
	}
	doc, err := s.e.bl.Get(s.t.Context(), rService, rStage, baseline.Ref{URI: row.BaselineRef, SHA256: row.BaselineSHA256})
	if err != nil || doc.Generation != gen {
		s.t.Fatalf("STATE baseline: generation %v, %v, want %d", doc.Generation, err, gen)
	}
	if gen > 1 { // contract-16: the op that closed the generation recorded the baseline STATE points at
		ops, err := s.e.store.ListOpsClosedAt(s.t.Context(), rPK, gen)
		if err != nil || len(ops) != 1 || ops[0].BaselineRef != row.BaselineRef || ops[0].BaselineSHA256 != row.BaselineSHA256 {
			s.t.Fatalf("generation %d: the OP row records %+v, STATE has %s %s (%v)", gen, ops, row.BaselineRef, row.BaselineSHA256, err)
		}
	}
}

// aliases requires both functions to serve version v at 100%.
func (s *seqRun) aliases(v string) {
	s.t.Helper()
	for _, k := range []string{"a", "b"} {
		if got := s.e.aliasVersion(s.t, k); got != v {
			s.t.Fatalf("alias of %s serves %s, want %s", k, got, v)
		}
	}
}

func (s *seqRun) versions(key string, want ...string) {
	s.t.Helper()
	if got := s.e.versionsOf(s.t, key); !slices.Equal(got, want) {
		s.t.Fatalf("versions of %s = %v, want %v", key, got, want)
	}
}

func (s *seqRun) noBlocked() {
	s.t.Helper()
	for g := int64(2); ; g++ {
		ops, err := s.e.store.ListOpsClosedAt(s.t.Context(), rPK, g)
		if err != nil || len(ops) == 0 {
			break
		}
		if ops[0].Status == model.OpBlocked || ops[0].BlockReason != "" {
			s.t.Fatalf("generation %d: operation %s is %s (%s)", g, ops[0].SK, ops[0].Status, ops[0].BlockReason)
		}
	}
	if st := s.e.cbvState(s.t); st.availability == model.AvailabilityBlocked {
		s.t.Fatalf("the service is BLOCKED: %+v", st)
	}
}

func newSeq(t *testing.T, keep int) *seqRun {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService() // A: version 1, alias live -> 1, generation 1
	return &seqRun{t: t, e: e, gh: fakes.NewGitHub(), keep: keep}
}

func TestRevertSequenceABCRevert(t *testing.T) {
	s := newSeq(t, 2) // keep 2: version 1 (A) is older than the two newest and only the baseline protects it
	shaB, shaC := strings.Repeat("b", 40), strings.Repeat("c", 40)

	// A is live: generation 1, version 1.
	s.state(1)
	s.aliases("1")

	// Deploy B.
	rep, err := s.deploy("B", shaB)
	if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK || rep.ClosedGeneration != 2 {
		t.Fatalf("deploy B: %v, %+v, want SUCCEEDED generation 2", err, rep)
	}
	s.state(2)
	s.closedAt(2, model.OpKindDeploy, model.OpSucceeded)
	s.aliases("2")

	// Revert to A (default: the generation before the current one).
	res, err := s.revert(0)
	if err != nil || res.Status != model.OpSucceeded || res.FromGeneration != 2 || res.ToGeneration != 1 || res.ClosedGeneration != 3 {
		t.Fatalf("revert to A: %v, %+v, want SUCCEEDED, 2 -> generation 3 holding generation 1", err, res)
	}
	s.state(3)
	if op := s.closedAt(3, model.OpKindRevert, model.OpSucceeded); op.RevertToGeneration != 1 {
		t.Fatalf("revert op = %+v", op)
	}
	s.aliases("1")

	// No drift after the revert: what the next deploy compares is exactly what AWS holds.
	st, _ := s.e.store.GetState(t.Context(), rPK)
	doc, err := s.e.bl.Get(t.Context(), rService, rStage, refOf(st))
	if err != nil {
		t.Fatal(err)
	}
	now, err := s.e.observe(t.Context(), "live", s.e.targets())
	if err != nil {
		t.Fatal(err)
	}
	if rep := planner.DetectDrift(&doc.Snapshot, now); rep.Drifted() {
		t.Fatalf("drift right after the revert: %+v", rep)
	}

	// Deploy C right after the revert: SUCCEEDED, no drift, no --adopt-drift, generation 4 built on generation 3.
	rep, err = s.deploy("C", shaC)
	if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK || rep.ClosedGeneration != 4 {
		t.Fatalf("deploy C: %v, %+v, want SUCCEEDED generation 4", err, rep)
	}
	s.state(4)
	c := s.closedAt(4, model.OpKindDeploy, model.OpSucceeded)
	if c.BaseGeneration != 3 || c.ReleaseSHA != shaC {
		t.Fatalf("op of C = %+v, want based on generation 3", c)
	}
	s.aliases("3")
	for _, k := range []string{"a", "b"} {
		// The prune kept the two newest (2, 3) and the version of the baseline C started from (1: the state of A): the
		// versions of A and B are all there. Without the protection of the baseline, keep 2 would have deleted version 1.
		s.versions(k, "1", "2", "3")
	}

	// Revert without target after C: the generation before C (3, the state of A) is a good one, C came from a deploy.
	res, err = s.revert(0)
	if err != nil || res.Status != model.OpSucceeded || res.FromGeneration != 4 || res.ToGeneration != 3 || res.ClosedGeneration != 5 {
		t.Fatalf("revert from C: %v, %+v, want SUCCEEDED, 4 -> generation 5 holding generation 3", err, res)
	}
	s.state(5)
	if op := s.closedAt(5, model.OpKindRevert, model.OpSucceeded); op.RevertToGeneration != 3 {
		t.Fatalf("revert op = %+v", op)
	}
	s.aliases("1")

	// A second revert without target: the current generation came from a revert, so it refuses (exit 1, nothing written).
	before, rows := s.e.mutations(), s.e.ddb.Len()
	_, err = s.revert(0)
	var re *recoverpkg.RevertRefusedError
	if !errors.Is(err, recoverpkg.ErrRevertRefused) || !errors.As(err, &re) {
		t.Fatalf("second revert: %v, want ErrRevertRefused", err)
	}
	for _, w := range []string{"generation 5 was reverted from generation 4", "went back to generation 3", "pass --to-generation 3"} {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("second revert: %v, want it to say %q", err, w)
		}
	}
	s.e.requireNoWrite(t, before, "the refused revert")
	if s.e.ddb.Len() != rows {
		t.Fatalf("the refused revert wrote rows: %d -> %d", rows, s.e.ddb.Len())
	}
	s.state(5)
	s.aliases("1")
	s.noBlocked()
}

// What the design guarantees about versions, and what it does not: the prune protects the version of the baseline
// the deploy started from (what a default revert needs) and every alias version, and keeps the N most recent. The version of
// B is none of those once keep is 1, so deploy C legitimately deletes it, and a revert to B's generation is then
// refused by the preflight naming the function and the version (nothing is moved).
func TestRevertSequenceKeepOneDeletesBButNeverWhatADefaultRevertNeeds(t *testing.T) {
	s := newSeq(t, 1)
	if _, err := s.deploy("B", strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.revert(0); err != nil {
		t.Fatal(err)
	}
	if rep, err := s.deploy("C", strings.Repeat("c", 40)); err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy C: %v, %+v", err, rep)
	}
	for _, k := range []string{"a", "b"} {
		s.versions(k, "1", "3") // 3 is live and the most recent, 1 is the baseline of C; B's version 2 is gone
	}
	s.aliases("3")
	// The default revert still works (generation 3 is the state of A, version 1).
	if res, err := s.revert(0); err != nil || res.ToGeneration != 3 {
		t.Fatalf("default revert after C: %v, %+v", err, res)
	}
	s.aliases("1")
	// Going to B is not possible any more, and it says why without touching anything.
	before := s.e.mutations()
	_, err := s.revert(2)
	var ref *recoverpkg.RevertRefusedError
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "version 2 no longer exists") || !strings.Contains(err.Error(), rService+"-"+rStage+"-a") {
		t.Fatalf("revert to B: %v, want a preflight refusal naming the function and version 2", err)
	}
	s.e.requireNoWrite(t, before, "the refused revert to B")
	s.aliases("1")
	s.noBlocked()
}
