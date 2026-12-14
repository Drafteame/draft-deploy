package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	prepareaction "github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// recoveryHook is the opt-in of the recoverable deploy as the CLI wires it. The
// hook is inert unless both --state-table and --package-bucket (or their
// environment variables) are set: recovery.Resolve(...).Enabled() is checked by
// Exec before it does anything with it.
func recoveryHook() *deployaction.Recovery {
	return &deployaction.Recovery{Flags: recovery.Flags, Getenv: os.Getenv, Package: preparePackage}
}

// build is `prepare` (a variable so a test can count compilations).
var build = func(ctx context.Context, o prepareaction.Options) (*prepareaction.Result, error) {
	return prepareaction.Exec(ctx, o)
}

// preparePackage gives the recoverable deploy its package. A RE-RUN of a request
// whose package is already in the bucket downloads it and verifies it (P2) and does
// NOT compile: a build with another toolchain would give another hash and the request
// would be refused as PackageMismatch. Only when the request has no package yet
// (a first run, an orphan request) does it run `prepare`, which builds and uploads
// it. It cannot live in actions/deploy: actions/prepare imports it.
func preparePackage(ctx context.Context, o deployaction.Options, req deployaction.PackageRequest) (string, error) {
	if hash, ok, err := existingPackage(ctx, req); err != nil {
		return "", err
	} else if ok {
		return hash, nil
	}
	cfg, err := recovery.Resolve(recovery.Flags, os.Getenv)
	if err != nil {
		return "", err
	}
	res, err := build(ctx, prepareaction.Options{
		ServiceDir: o.ServiceDir, ServiceName: o.ServiceName, Stage: o.Stage, Profile: o.Profile,
		Bucket: cfg.PackageBucket, StateTable: cfg.StateTable, ReleaseID: runpkg.CheckoutSHA(os.Getenv), Function: o.Function,
	})
	if err != nil {
		return "", err
	}
	if res == nil || res.Manifest.Hash == "" {
		return "", errors.New("prepare returned no package hash")
	}
	if req.Prepared != nil {
		// The manifest of this run carries the generation prepare read just now; the one stored in S3 may be older.
		req.Prepared.BaseGeneration = res.Manifest.BaseGeneration
		req.Prepared.Functions = len(res.Manifest.Functions)
	}
	return res.Manifest.Hash, nil
}

// existingPackage looks the request up in the state table; when it points at an
// operation with a package, the package is verified and its hash returned.
func existingPackage(ctx context.Context, req deployaction.PackageRequest) (string, bool, error) {
	if req.RequestID == "" || req.Clients == nil {
		return "", false, nil
	}
	st, err := store.New(req.Clients.DynamoDB, req.StateTable)
	if err != nil {
		return "", false, err
	}
	res, err := st.ResolveRequest(ctx, model.PartitionKey(req.Account, req.Region, req.Service, req.Stage), store.RequestHash(req.RequestID))
	if err != nil {
		return "", false, fmt.Errorf("looking up the request: %w", err)
	}
	if res.Class == store.RequestNew || res.Class == store.RequestOrphan || res.Op.PackageRef == "" {
		return "", false, nil
	}
	hash := path.Base(path.Dir(res.Op.PackageRef)) // s3://<bucket>/packages/<service>/<stage>/<hash>/manifest.json
	if _, err := pkgstore.New(req.Clients.S3, req.Bucket).Verify(ctx, req.Service, req.Stage, req.Account, req.Region, hash); err != nil {
		return "", false, fmt.Errorf("the package of this request is in the bucket but does not verify: %w", err)
	}
	return hash, true, nil
}
