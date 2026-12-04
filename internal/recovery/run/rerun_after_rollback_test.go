package run

// Re-run of a package after its own ROLLED_BACK (planner.IsRerunOfLastRelease). The package was
// prepared against generation N; the rollback closed N -> N+1 with the previous content live. The same
// package is accepted at N+1 only when the operation that closed N+1 is ROLLED_BACK and ran the same
// package; every other generation jump stays ErrStalePackage. The tests go through the whole deploy on
// the fakes of the testkit and check the rows, not only the error.

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// rarDeploy runs a deploy of hash with the given request id; errPct is the number of errors out of
// 1000 invocations of the new version (100 rolls it back, 0 deploys it).
func rarDeploy(t *testing.T, e *env, hash, req string, errPct float64) (Report, error) {
	t.Helper()
	return Deploy(t.Context(), e.cbvDeps(cbvTraffic(errPct)), withRequest(e.execInput(hash, "x-"+req), req))
}

func rarRequireRolledBack(t *testing.T, rep Report, err error) {
	t.Helper()
	var rb *RolledBackError
	if !errors.As(err, &rb) || rep.Result != string(model.OpRolledBack) || rep.ExitCode != ExitNotDeployed {
		t.Fatalf("err = %v, report = %+v, want ROLLED_BACK with exit code 3", err, rep)
	}
}

func rarRequireStale(t *testing.T, e *env, rep Report, err error, mutations, rows int, gen int64) {
	t.Helper()
	var se *planner.StalePackageError
	if !errors.Is(err, planner.ErrStalePackage) || !errors.As(err, &se) || rep.ExitCode == ExitOK {
		t.Fatalf("err = %v, report = %+v, want ErrStalePackage and a non-zero exit code", err, rep)
	}
	if se.Current != gen {
		t.Fatalf("stale error says the service is at %d, want %d", se.Current, gen)
	}
	e.requireNoWrite(t, mutations, "a stale package")
	if n := e.ddb.Len(); n != rows {
		t.Fatalf("rows = %d, want %d: a stale package must not write anything", n, rows)
	}
	requireFree(t, e.cbvState(t), gen)
}

// (1) The re-run of the same package after its ROLLED_BACK proceeds and ends SUCCEEDED: the new OP is
// based on the current generation (2), closes it to 3, and the baseline serves the new version.
func TestRerunAfterRollback_SamePackageProceedsAndSucceeds(t *testing.T) {
	e, h := cbvService(t)
	rep1, err := rarDeploy(t, e, h, "req-1", 100)
	rarRequireRolledBack(t, rep1, err)
	requireFree(t, e.cbvState(t), 2)
	e.requireBaselineServes(t, e.cbvState(t), "1")
	if rolled := e.op(t, rep1.OperationID); rolled.BaseGeneration != 1 || rolled.ClosedGeneration != 2 {
		t.Fatalf("rolled back op base/closed = %d/%d, want 1/2", rolled.BaseGeneration, rolled.ClosedGeneration)
	}

	rep2, err := rarDeploy(t, e, h, "req-2", 0)
	if err != nil || rep2.ExitCode != ExitOK || rep2.Result != string(model.OpSucceeded) {
		t.Fatalf("re-run of the same package: %v, %+v, want SUCCEEDED, exit 0", err, rep2)
	}
	if rep2.OperationID == rep1.OperationID {
		t.Fatal("the re-run reused the rolled back operation")
	}
	op := e.op(t, rep2.OperationID)
	if op.Status != model.OpSucceeded || op.BaseGeneration != 2 || op.ClosedGeneration != 3 || op.ReauthorizedBy != "" {
		t.Fatalf("re-run op = %+v, want SUCCEEDED, base 2, closed 3, not reauthorized", op)
	}
	requireFree(t, e.cbvState(t), 3)
	if v := e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("the alias serves %q, want the new version 2", v)
	}
	// The baseline is the CURRENT one (generation 3), written by the re-run.
	e.requireBaselineServes(t, e.cbvState(t), "2")
}

// (1b) A re-run with the SAME request id keeps the existing answer: the request resolves to the rolled back
// operation (exit 3, NotDeployed), nothing runs and nothing is written. A new request id is what re-runs.
func TestRerunAfterRollback_SameRequestIDKeepsItsAnswer(t *testing.T) {
	e, h := cbvService(t)
	rep1, err := rarDeploy(t, e, h, "req-1", 100)
	rarRequireRolledBack(t, rep1, err)
	mutations, rows := e.mutations(), e.ddb.Len()

	rep, err := rarDeploy(t, e, h, "req-1", 0)
	var nd *NotDeployedError
	if !errors.As(err, &nd) || nd.Status != model.OpRolledBack || rep.ExitCode != ExitNotDeployed || rep.OperationID != rep1.OperationID {
		t.Fatalf("same request id: %v, %+v, want the rolled back operation %s answered, exit 3", err, rep, rep1.OperationID)
	}
	e.requireNoWrite(t, mutations, "a repeated request id")
	if n := e.ddb.Len(); n != rows {
		t.Fatalf("rows = %d, want %d", n, rows)
	}
	requireFree(t, e.cbvState(t), 2)
}

// (2) The generation moved because ANOTHER package closed (SUCCEEDED): the same package of the earlier deploy is
// still stale even though the service is exactly one generation ahead.
func TestRerunAfterRollback_OtherPackageSucceededStaysStale(t *testing.T) {
	e, h1 := cbvService(t)
	h2 := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a3"})
	rep, err := rarDeploy(t, e, h2, "req-2", 0)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the other package: %v, %+v", err, rep)
	}
	mutations, rows := e.mutations(), e.ddb.Len()

	rep, err = rarDeploy(t, e, h1, "req-1", 0)
	rarRequireStale(t, e, rep, err, mutations, rows, 2)
}

// (2b) The last close is a ROLLED_BACK, but of ANOTHER package: the package is stale. Only the identity of the
// package that was rolled back (packageRef) lets the re-run through.
func TestRerunAfterRollback_OtherPackageRolledBackStaysStale(t *testing.T) {
	e, h1 := cbvService(t)
	h2 := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a3"})
	rep, err := rarDeploy(t, e, h2, "req-2", 100)
	rarRequireRolledBack(t, rep, err)
	mutations, rows := e.mutations(), e.ddb.Len()

	rep, err = rarDeploy(t, e, h1, "req-1", 0)
	rarRequireStale(t, e, rep, err, mutations, rows, 2)
	// And the package that WAS rolled back is the one that re-runs.
	rep, err = rarDeploy(t, e, h2, "req-3", 0)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("re-run of the package that was rolled back: %v, %+v", err, rep)
	}
	requireFree(t, e.cbvState(t), 3)
}

// (3) Two consecutive rollbacks: the package is now two generations behind (base 1, STATE 3), so it is stale
// even though the last close is again a ROLLED_BACK of the same package.
func TestRerunAfterRollback_TwoConsecutiveRollbacksStaysStale(t *testing.T) {
	e, h := cbvService(t)
	rep, err := rarDeploy(t, e, h, "req-1", 100)
	rarRequireRolledBack(t, rep, err)
	rep, err = rarDeploy(t, e, h, "req-2", 100) // accepted (one behind) and rolled back again
	rarRequireRolledBack(t, rep, err)
	requireFree(t, e.cbvState(t), 3)
	if op := e.op(t, rep.OperationID); op.BaseGeneration != 2 || op.ClosedGeneration != 3 {
		t.Fatalf("second rollback base/closed = %d/%d, want 2/3", op.BaseGeneration, op.ClosedGeneration)
	}
	mutations, rows := e.mutations(), e.ddb.Len()

	rep, err = rarDeploy(t, e, h, "req-3", 0)
	rarRequireStale(t, e, rep, err, mutations, rows, 3)
}

// A FAILED close leaves the generation alone, so the package is not stale and the re-run proceeds as before
// (no rule involved).
func TestRerunAfterRollback_FailedCloseIsNotStale(t *testing.T) {
	e, h := cbvService(t)
	e.failHealth("a", "2")
	rep, err := rarDeploy(t, e, h, "req-1", 0)
	if err == nil || rep.Result != string(model.OpFailed) {
		t.Fatalf("first deploy: %v, %+v, want FAILED", err, rep)
	}
	requireFree(t, e.cbvState(t), 1)
	e.lam.SetInvokeHandler(e.names["a"], "2", nil)
	rep, err = rarDeploy(t, e, h, "req-2", 0)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("re-run after a FAILED close: %v, %+v", err, rep)
	}
	if op := e.op(t, rep.OperationID); op.BaseGeneration != 1 || op.ClosedGeneration != 2 {
		t.Fatalf("op base/closed = %d/%d, want 1/2 (the generation never moved)", op.BaseGeneration, op.ClosedGeneration)
	}
}

// The pure rule, one case per condition and per status that is not ROLLED_BACK.
func TestIsRerunOfLastRelease_Table(t *testing.T) {
	const ref = "s3://bucket/packages/svc/stage/h1/manifest.json"
	closed := func(status model.OpStatus, gen int64, pkg string) *model.Op {
		return &model.Op{Status: status, ClosedGeneration: gen, PackageRef: pkg}
	}
	cases := []struct {
		name          string
		base, current int64
		last          *model.Op
		want          bool
	}{
		{"same package rolled back, one ahead", 1, 2, closed(model.OpRolledBack, 2, ref), true},
		{"no op found", 1, 2, nil, false},
		{"other package rolled back", 1, 2, closed(model.OpRolledBack, 2, ref+".other"), false},
		{"empty package ref", 1, 2, closed(model.OpRolledBack, 2, ""), false},
		{"succeeded, one ahead", 1, 2, closed(model.OpSucceeded, 2, ref), true},
		{"succeeded, two ahead (the package is still the last release)", 1, 3, closed(model.OpSucceeded, 3, ref), true},
		{"succeeded, other package", 1, 2, closed(model.OpSucceeded, 2, ref+".other"), false},
		{"adopted", 1, 2, closed(model.OpAdopted, 2, ref), false},
		{"failed", 1, 2, closed(model.OpFailed, 2, ref), false},
		{"cancelled", 1, 2, closed(model.OpCancelled, 2, ref), false},
		{"two ahead", 1, 3, closed(model.OpRolledBack, 3, ref), false},
		{"same generation (not stale at all)", 1, 1, closed(model.OpRolledBack, 1, ref), false},
		{"the op closed another generation", 1, 2, closed(model.OpRolledBack, 1, ref), false},
		{"behind the package", 3, 2, closed(model.OpRolledBack, 2, ref), false},
	}
	for _, c := range cases {
		if got := planner.IsRerunOfLastRelease(c.base, c.current, c.last, ref); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// Re-prepare path: preparing the same code again after the rollback (now against generation 2) gives the SAME
// package hash (BaseGeneration is not part of the hash) and keeps the manifest of the first upload (base 1),
// so the package identity is stable and the re-run proceeds. Once that re-run SUCCEEDED (generation 3) the
// package is the last release, so it is not stale at any distance (see planner.IsRerunOfLastRelease).
func TestRerunAfterRollback_RePreparedSamePackageProceedsThenIsTheLastRelease(t *testing.T) {
	e, h := cbvService(t)
	rep, err := rarDeploy(t, e, h, "req-1", 100)
	rarRequireRolledBack(t, rep, err)

	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a2"}) // prepare again, same code, base read is now 2
	if h2 != h {
		t.Fatalf("re-prepare gave hash %s, want the same %s", h2, h)
	}
	pkg, err := e.pkgs.Verify(t.Context(), rService, rStage, rAccount, rRegion, h2)
	if err != nil || pkg.Manifest.BaseGeneration == nil || *pkg.Manifest.BaseGeneration != 1 {
		t.Fatalf("manifest after the re-prepare: base %v, err %v, want the first upload's base 1", pkg.Manifest.BaseGeneration, err)
	}

	rep, err = rarDeploy(t, e, h2, "req-2", 0)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("deploy of the re-prepared package: %v, %+v", err, rep)
	}
	requireFree(t, e.cbvState(t), 3)

	_, err = rarDeploy(t, e, h2, "req-3", 0)
	if errors.Is(err, planner.ErrStalePackage) {
		t.Fatalf("the last release was refused as stale: %v", err)
	}
}

// An empty package reference never matches, even against an OP row that has none.
func TestIsRerunOfLastRelease_EmptyRefNeverMatches(t *testing.T) {
	if planner.IsRerunOfLastRelease(1, 2, &model.Op{Status: model.OpRolledBack, ClosedGeneration: 2}, "") {
		t.Fatal("an empty package reference matched an OP without one")
	}
}

// rarQueryFail makes every Query answer err (the read of the OP rows of a partition).
type rarQueryFail struct {
	awsapi.DynamoDB
	err error
}

func (q rarQueryFail) Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return nil, q.err
}

// rarDeployWith is rarDeploy with a hook on the deps (a Store over another DynamoDB, for instance).
func rarDeployWith(t *testing.T, e *env, hash, req string, tweak func(*Deps)) (Report, error) {
	t.Helper()
	d := e.cbvDeps(cbvTraffic(0))
	tweak(&d)
	return Deploy(t.Context(), d, withRequest(e.execInput(hash, "x-"+req), req))
}

// Fail closed: two OP rows that closed generation 2 (a corrupted ledger, both ROLLED_BACK of the same package)
// must not be read as "the" last OP: the package stays stale and nothing is written.
func TestRerunAfterRollback_TwoOpsClosedAtTheSameGenerationStaysStale(t *testing.T) {
	e, h := cbvService(t)
	rep, err := rarDeploy(t, e, h, "req-1", 100)
	rarRequireRolledBack(t, rep, err)
	twin := e.op(t, rep.OperationID)
	twin.SK = model.OpSK("op-twin")
	if err := e.store.Do(t.Context(), store.Create(twin)); err != nil {
		t.Fatal(err)
	}
	mutations, rows := e.mutations(), e.ddb.Len()

	rep, err = rarDeploy(t, e, h, "req-2", 0)
	rarRequireStale(t, e, rep, err, mutations, rows, 2)
}

// Fail closed: when the read of the OP rows fails the package is NOT accepted. The error is stale (so a caller
// that tests errors.Is(ErrStalePackage) never sees an acceptance) and carries the read error.
func TestRerunAfterRollback_QueryErrorStaysStale(t *testing.T) {
	e, h := cbvService(t)
	rep, err := rarDeploy(t, e, h, "req-1", 100)
	rarRequireRolledBack(t, rep, err)
	mutations, rows := e.mutations(), e.ddb.Len()
	boom := errors.New("dynamodb: query exploded")

	rep, err = rarDeployWith(t, e, h, "req-2", func(d *Deps) {
		st, serr := store.New(rarQueryFail{DynamoDB: e.flaky, err: boom}, rTable, store.WithClock(e.clk.Now))
		if serr != nil {
			t.Fatal(serr)
		}
		d.Store = st
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the read error in the chain", err)
	}
	rarRequireStale(t, e, rep, err, mutations, rows, 2)
}

// A package of the same content that an earlier run prepared (its manifest keeps the base of that first prepare) is as
// fresh as the invocation that prepared it again: the redeploy of an older commit after another deploy closed proceeds, based
// on the generation prepare read, and does not need a reauthorization.
func TestRedeployOfAnOlderPackageTakesTheBaseOfItsPrepare(t *testing.T) {
	e, h1 := cbvService(t)
	h2 := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a3"})
	rep, err := rarDeploy(t, e, h2, "req-2", 0)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the other package: %v, %+v", err, rep)
	}
	in := withRequest(e.execInput(h1, "x-req-3"), "req-3")
	in.PreparedBase = i64(2) // prepare read generation 2 just now; the manifest in S3 says 1
	rep, err = Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), in)
	if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("redeploy of the older package: %v, %+v", err, rep)
	}
	if op := e.op(t, rep.OperationID); op.BaseGeneration != 2 || op.ClosedGeneration != 3 || op.ReauthorizedBy != "" {
		t.Fatalf("redeploy op = %+v, want base 2, closed 3, not reauthorized", op)
	}
}

// A deploy that closes between the read of prepare and the reservation still makes the package stale.
func TestPreparedBaseBehindTheServiceStaysStale(t *testing.T) {
	e, h1 := cbvService(t)
	h2 := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a3"})
	rep, err := rarDeploy(t, e, h2, "req-2", 0)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the other package: %v, %+v", err, rep)
	}
	mutations, rows := e.mutations(), e.ddb.Len()
	in := withRequest(e.execInput(h1, "x-req-3"), "req-3")
	in.PreparedBase = i64(1) // read before the other deploy closed
	rep, err = Deploy(t.Context(), e.cbvDeps(cbvTraffic(0)), in)
	rarRequireStale(t, e, rep, err, mutations, rows, 2)
}
