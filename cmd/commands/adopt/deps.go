package adopt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"

	pkgaws "github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"

	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
)

// newDeps builds the production collaborators from the one aws.Config of the run.
// It is the only place of the command that creates clients; tests replace it. The
// clients of the recoverable mode come from recovery.Activate (the only way to get
// them) and Lambda is only ever READ: observe takes a reader, so adopt cannot
// change a function.
var newDeps = func(ctx context.Context, cfg recovery.Config, o options) (deps, error) {
	awscfg, err := pkgaws.LoadConfig(ctx, o.Profile)
	if err != nil {
		return deps{}, err
	}
	account, region := o.Account, o.Region
	if account == "" {
		if account, err = pkgaws.GetAccountID(ctx, awscfg); err != nil {
			return deps{}, fmt.Errorf("resolving account: %w", err)
		}
	}
	if region == "" {
		region = awscfg.Region
	}
	clients, err := recovery.Activate(ctx, cfg, recovery.NewClientFactory(awscfg))
	if err != nil {
		return deps{}, err
	}
	if clients == nil {
		return deps{}, errors.New("recoverable mode resolved enabled but produced no clients")
	}
	st, err := store.New(clients.DynamoDB, cfg.StateTable)
	if err != nil {
		return deps{}, err
	}
	pkgs := pkgstore.New(clients.S3, cfg.PackageBucket)
	reader := lambdaclient.Lambda(awscfg, nil)
	alias := o.Alias
	d := recoverpkg.AdoptDeps{
		Store:    st,
		Baseline: baseline.NewS3(clients.S3, cfg.PackageBucket),
		Observe: func(ctx context.Context, targets []observe.Target) (model.Snapshot, error) {
			return observe.Observe(ctx, awsapi.LambdaReader(reader), alias, targets)
		},
		PackageFunctions: func(ctx context.Context, ref string) ([]observe.Target, error) {
			// s3://<bucket>/packages/<service>/<stage>/<hash>/manifest.json
			pkg, err := pkgs.Verify(ctx, o.Service, o.Stage, account, region, path.Base(path.Dir(ref)))
			if err != nil {
				return nil, err
			}
			out := make([]observe.Target, 0, len(pkg.Manifest.Functions))
			for k, f := range pkg.Manifest.Functions {
				out = append(out, observe.Target{Key: k, Name: f.Name})
			}
			return out, nil
		},
	}
	run := recoverpkg.AdoptRunDeps{AdoptDeps: d}
	// The token is only needed to take over a BLOCKED service; a free one is
	// adopted without GitHub.
	if token := firstNonEmpty(os.Getenv("GITHUB_TOKEN"), os.Getenv("GH_TOKEN")); token != "" {
		run.GitHub = &recoverpkg.GitHubREST{Token: token, BaseURL: firstNonEmpty(os.Getenv("GITHUB_API_URL"), recoverpkg.DefaultGitHubAPI)}
	}
	return deps{AdoptRunDeps: run, PK: model.PartitionKey(account, region, o.Service, o.Stage)}, nil
}
