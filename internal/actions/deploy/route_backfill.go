package deploy

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
)

// pastDefinition is the HTTP API definition a service had at one git revision: its route keys and the hash of its
// OpenAPI document, as a RECONCILE step records them. err says why it could not be rebuilt.
type pastDefinition struct {
	routes []string
	hash   string
	err    error
}

// backfillDerive rebuilds the routes a RECONCILE step declared, for steps written before the routes were recorded.
// It asks at for the definition at the step's revision and keeps the routes only when that definition hashes to the
// one the step recorded. Each revision is rebuilt once.
// report, when set, is told each revision that could not be rebuilt and why.
func backfillDerive(at func(revision string) pastDefinition, report func(revision string, err error)) httpapisteps.Derive {
	cache := map[string]pastDefinition{}
	return func(revision, openapiHash string) ([]string, bool) {
		if revision == "" || openapiHash == "" {
			return nil, false
		}
		past, ok := cache[revision]
		if !ok {
			past = at(revision)
			cache[revision] = past
		}
		if past.err == nil && past.hash != openapiHash {
			past.err = fmt.Errorf("the rebuilt hash %s is not the recorded %s", past.hash, openapiHash)
		}
		if past.err != nil {
			if report != nil {
				report(revision, past.err)
			}
			return nil, false
		}
		return past.routes, true
	}
}

// gitDefinitionAt rebuilds the HTTP API definition of serviceDir at revision: it reads the service directory from the
// commit with git archive (the working tree is not touched), compiles its service.pkl for the same stage, account and
// region, and returns the route keys and the definition hash.
func gitDefinitionAt(ctx context.Context, serviceDir, stage, accountID, region string) func(revision string) pastDefinition {
	return func(revision string) pastDefinition {
		def, err := definitionAt(ctx, serviceDir, revision, stage, accountID, region)
		if err != nil {
			return pastDefinition{err: err}
		}
		return def
	}
}

func definitionAt(ctx context.Context, serviceDir, revision, stage, accountID, region string) (pastDefinition, error) {
	abs, err := filepath.Abs(serviceDir)
	if err != nil {
		return pastDefinition{}, err
	}
	top, err := gitOutput(ctx, abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return pastDefinition{}, fmt.Errorf("locating the repository: %w", err)
	}
	rel, err := filepath.Rel(top, abs)
	if err != nil {
		return pastDefinition{}, err
	}
	if err := ensureCommit(ctx, top, revision); err != nil {
		return pastDefinition{}, err
	}
	tmp, err := os.MkdirTemp("", "draft-deploy-backfill-")
	if err != nil {
		return pastDefinition{}, err
	}
	defer os.RemoveAll(tmp)
	tarPath := filepath.Join(tmp, "service.tar")
	archive, err := os.Create(tarPath)
	if err != nil {
		return pastDefinition{}, err
	}
	// The PKL of a service imports shared modules from the repository's config/ directory, so that is archived too.
	cmd := exec.CommandContext(ctx, "git", "-C", top, "archive", "--format=tar", revision, "--", rel, sharedPKLDir)
	cmd.Stdout = archive
	runErr := cmd.Run()
	archive.Close()
	if runErr != nil {
		return pastDefinition{}, fmt.Errorf("reading %s at %s: %w", rel, revision, runErr)
	}
	src := filepath.Join(tmp, "src")
	if err := os.MkdirAll(src, 0o700); err != nil {
		return pastDefinition{}, err
	}
	if out, err := exec.CommandContext(ctx, "tar", "-xf", tarPath, "-C", src).CombinedOutput(); err != nil {
		return pastDefinition{}, fmt.Errorf("extracting %s at %s: %w: %s", rel, revision, err, strings.TrimSpace(string(out)))
	}
	svc, err := loadServiceConfig(ctx, filepath.Join(src, rel), stage, accountID, region)
	if err != nil {
		return pastDefinition{}, fmt.Errorf("evaluating service.pkl at %s: %w", revision, err)
	}
	desired, err := httpapi.Compile(svc)
	if err != nil {
		return pastDefinition{}, fmt.Errorf("compiling the HTTP API at %s: %w", revision, err)
	}
	routes := make([]string, 0, len(desired.Routes))
	for _, r := range desired.Routes {
		routes = append(routes, r.Key)
	}
	sort.Strings(routes)
	return pastDefinition{routes: routes, hash: desired.Hash}, nil
}

// sharedPKLDir is the repository directory the services' PKL modules import from, relative to the repository root.
const sharedPKLDir = "config"

// ensureCommit makes revision available in the repository at top. A deploy checks its branch out shallow, so the
// commits of earlier deploys are usually missing: they are fetched by SHA from origin, without blobs (git archive
// fetches the blobs it reads).
func ensureCommit(ctx context.Context, top, revision string) error {
	if _, err := gitOutput(ctx, top, "cat-file", "-e", revision+"^{commit}"); err == nil {
		return nil
	}
	if _, err := gitOutput(ctx, top, "fetch", "--depth=1", "--filter=blob:none", "--no-tags", "origin", revision); err != nil {
		return fmt.Errorf("fetching %s from origin: %w", revision, err)
	}
	if _, err := gitOutput(ctx, top, "cat-file", "-e", revision+"^{commit}"); err != nil {
		return fmt.Errorf("%s is not in the repository after fetching it: %w", revision, err)
	}
	return nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
