package deploy

import (
	"context"
	"testing"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	prepareaction "github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

func packageFixture(t *testing.T) (deployaction.PackageRequest, string, *store.Store) {
	t.Helper()
	ddb := fakeddb.NewDynamoDB("state")
	s3c := fakes.NewS3(nil)
	s3c.CreateBucket("bkt", true)
	st, err := store.New(ddb, "state")
	if err != nil {
		t.Fatal(err)
	}
	// An uploaded package, as `prepare` leaves it.
	m := model.Manifest{Version: model.ManifestVersion, Service: "svc", Stage: "dev", Account: "123456789012", Region: "us-east-1",
		Functions: map[string]model.ManifestFunction{"a": {Name: "svc-dev-a", ZipSHA256: pkgstore.SHA256Hex([]byte("zip"))}}}
	h, err := pkgstore.ComputeHash(m)
	if err != nil {
		t.Fatal(err)
	}
	m.Hash = h
	f := m.Functions["a"]
	f.ZipKey = pkgstore.ZipKey("svc", "dev", h, "a")
	m.Functions["a"] = f
	if _, err := pkgstore.New(s3c, "bkt").Upload(t.Context(), m, map[string][]byte{"a": []byte("zip")}); err != nil {
		t.Fatal(err)
	}
	req := deployaction.PackageRequest{Service: "svc", Stage: "dev", Account: "123456789012", Region: "us-east-1", RequestID: "req-1",
		StateTable: "state", Bucket: "bkt", Clients: &recovery.Clients{DynamoDB: ddb, S3: s3c}}
	return req, h, st
}

// start records the first run of the request: an operation that points at the package.
func start(t *testing.T, st *store.Store, req deployaction.PackageRequest, hash string) {
	t.Helper()
	pk := model.PartitionKey(req.Account, req.Region, req.Service, req.Stage)
	ref := "s3://bkt/" + pkgstore.ManifestKey(req.Service, req.Stage, hash)
	op := model.Op{Key: model.Key{PK: pk, SK: model.OpSK("op-1")}, Kind: model.OpKindDeploy, Status: model.OpBlocked, Direction: model.DirectionForward, Revision: 1, PackageRef: ref}
	if err := st.Transact(t.Context(), store.Create(op), store.CreateRequestWrite(pk, store.RequestHash(req.RequestID), "op-1")); err != nil {
		t.Fatal(err)
	}
}

// A re-run of a request whose package is in the bucket verifies it and does not
// compile, even when the toolchain would now produce another hash.
func TestARerunUsesTheExistingPackageAndNeverCompiles(t *testing.T) {
	req, hash, st := packageFixture(t)
	start(t, st, req, hash)
	compiled := 0
	old := build
	t.Cleanup(func() { build = old })
	build = func(context.Context, prepareaction.Options) (*prepareaction.Result, error) {
		compiled++
		return &prepareaction.Result{Manifest: model.Manifest{Hash: "another-toolchain-hash"}}, nil
	}
	got, err := preparePackage(t.Context(), deployaction.Options{}, req)
	if err != nil || got != hash || compiled != 0 {
		t.Fatalf("hash %q (want %q) compiled %d err %v", got, hash, compiled, err)
	}
}

// With no request id, or a request that has no operation yet, `prepare` runs.
func TestAFirstRunCompiles(t *testing.T) {
	req, hash, _ := packageFixture(t)
	compiled := 0
	old := build
	t.Cleanup(func() { build = old })
	build = func(context.Context, prepareaction.Options) (*prepareaction.Result, error) {
		compiled++
		return &prepareaction.Result{Manifest: model.Manifest{Hash: hash}}, nil
	}
	t.Setenv(recovery.EnvStateTable, "state")
	t.Setenv(recovery.EnvPackageBucket, "bkt")
	if got, err := preparePackage(t.Context(), deployaction.Options{}, req); err != nil || got != hash || compiled != 1 {
		t.Fatalf("first run: %q %v compiled %d", got, err, compiled)
	}
	req.RequestID = ""
	if _, err := preparePackage(t.Context(), deployaction.Options{}, req); err != nil || compiled != 2 {
		t.Fatalf("no request id: %v compiled %d", err, compiled)
	}
}

// A package that is in the bucket but does not verify is an error, not a recompile.
func TestATamperedExistingPackageIsAnErrorNotARecompile(t *testing.T) {
	req, hash, st := packageFixture(t)
	start(t, st, req, hash)
	req.Bucket = "empty"
	req.Clients.S3.(*fakes.S3).CreateBucket("empty", true)
	compiled := 0
	old := build
	t.Cleanup(func() { build = old })
	build = func(context.Context, prepareaction.Options) (*prepareaction.Result, error) {
		compiled++
		return nil, nil
	}
	if _, err := preparePackage(t.Context(), deployaction.Options{}, req); err == nil || compiled != 0 {
		t.Fatalf("err %v compiled %d", err, compiled)
	}
}

// A request whose operation has no row yet (an orphan: the first run died between the
// request and the operation) has no package: `prepare` runs.
func TestAnOrphanRequestIsNotAnExistingPackage(t *testing.T) {
	req, hash, st := packageFixture(t)
	pk := model.PartitionKey(req.Account, req.Region, req.Service, req.Stage)
	if err := st.Transact(t.Context(), store.CreateRequestWrite(pk, store.RequestHash(req.RequestID), "op-ghost")); err != nil {
		t.Fatal(err)
	}
	compiled := 0
	old := build
	t.Cleanup(func() { build = old })
	build = func(context.Context, prepareaction.Options) (*prepareaction.Result, error) {
		compiled++
		return &prepareaction.Result{Manifest: model.Manifest{Hash: hash}}, nil
	}
	t.Setenv(recovery.EnvStateTable, "state")
	t.Setenv(recovery.EnvPackageBucket, "bkt")
	if got, err := preparePackage(t.Context(), deployaction.Options{}, req); err != nil || got != hash || compiled != 1 {
		t.Fatalf("%q %v compiled %d", got, err, compiled)
	}
}

// A `prepare` that ran for this invocation hands its read of STATE.generation to the deploy: the manifest in S3 may keep the
// older one of the first prepare of the same content. A re-run that reuses its package prepared nothing.
func TestAPreparedPackageReportsTheGenerationItRead(t *testing.T) {
	req, hash, st := packageFixture(t)
	gen := int64(57)
	old := build
	t.Cleanup(func() { build = old })
	build = func(context.Context, prepareaction.Options) (*prepareaction.Result, error) {
		return &prepareaction.Result{Manifest: model.Manifest{Hash: hash, BaseGeneration: &gen}}, nil
	}
	var prepared deployaction.PreparedPackage
	req.Prepared = &prepared
	if _, err := preparePackage(t.Context(), deployaction.Options{}, req); err != nil {
		t.Fatal(err)
	}
	if prepared.BaseGeneration == nil || *prepared.BaseGeneration != 57 {
		t.Fatalf("prepared base = %v, want 57", prepared.BaseGeneration)
	}

	start(t, st, req, hash)
	prepared = deployaction.PreparedPackage{}
	if _, err := preparePackage(t.Context(), deployaction.Options{}, req); err != nil || prepared.BaseGeneration != nil {
		t.Fatalf("a re-run that reuses its package reported a base %v (err %v)", prepared.BaseGeneration, err)
	}
}
