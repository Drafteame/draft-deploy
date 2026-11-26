package deploy

import (
	"context"
	"errors"
	"os"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	prepareaction "github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/recovery"
)

// recoveryHook is the opt-in of the recoverable deploy as the CLI wires it. The
// hook is inert unless both --state-table and --package-bucket (or their
// environment variables) are set: recovery.Resolve(...).Enabled() is checked by
// Exec before it does anything with it.
func recoveryHook() *deployaction.Recovery {
	return &deployaction.Recovery{Flags: recovery.Flags, Getenv: os.Getenv, Package: preparePackage}
}

// preparePackage is `prepare`, run first by the recoverable deploy (which compiles
// nothing itself): it builds and uploads the package of the service and returns
// its hash. The package records the base generation (L4) because the state table is
// set. It cannot live in actions/deploy: actions/prepare imports it.
func preparePackage(ctx context.Context, o deployaction.Options) (string, error) {
	cfg, err := recovery.Resolve(recovery.Flags, os.Getenv)
	if err != nil {
		return "", err
	}
	res, err := prepareaction.Exec(ctx, prepareaction.Options{
		ServiceDir: o.ServiceDir, ServiceName: o.ServiceName, Stage: o.Stage, Profile: o.Profile,
		Bucket: cfg.PackageBucket, StateTable: cfg.StateTable, ReleaseID: os.Getenv("GITHUB_SHA"),
	})
	if err != nil {
		return "", err
	}
	if res == nil || res.Manifest.Hash == "" {
		return "", errors.New("prepare returned no package hash")
	}
	return res.Manifest.Hash, nil
}
